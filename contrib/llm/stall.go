package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"time"
)

// ErrStreamStalled 表示流式响应在空闲超时内没有收到任何数据。
var ErrStreamStalled = errors.New("llm: stream stalled")

// StallTimeout 给 Stream 加空闲超时:连续 idle 时间收不到任何 chunk 就取消底层请求,
// 返回包装了 ErrStreamStalled 的错误。只计等待上游的时间,下游处理 chunk 的耗时不计入。
// idle<=0 时原样透传。Generate 原样透传,整体时限用 ctx deadline 控制。
//
// 推理模型可能长时间不出 token,idle 不宜过小(参考:chat 接口 2 分钟,推理模型 5 分钟)。
// 首个 chunk 之前卡住属于建流失败,外层套 Retry 即可重试;已产出部分内容后卡住,
// 由 agent.Runner 的 Recovery.MaxRegenerations 丢弃已产出内容后整条重新生成。
func StallTimeout(c Client, idle time.Duration) Client {
	return &stallClient{c: c, idle: idle}
}

type stallClient struct {
	c    Client
	idle time.Duration
}

func (s *stallClient) Generate(ctx context.Context, req Request) (*Response, error) {
	return s.c.Generate(ctx, req)
}

func (s *stallClient) Stream(ctx context.Context, req Request) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		if s.idle <= 0 {
			for chunk, err := range s.c.Stream(ctx, req) {
				if !yield(chunk, err) {
					return
				}
			}
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		timer := time.AfterFunc(s.idle, cancel)
		defer timer.Stop()
		stallErr := fmt.Errorf("%w: no data for %s", ErrStreamStalled, s.idle)

		for chunk, err := range s.c.Stream(ctx, req) {
			// 计时器总在等待上游期间处于激活状态,Stop 返回 false 即已触发超时。
			if !timer.Stop() {
				yield(Chunk{}, stallErr)
				return
			}
			if !yield(chunk, err) || err != nil {
				return
			}
			timer.Reset(s.idle)
		}
		if !timer.Stop() {
			yield(Chunk{}, stallErr)
		}
	}
}

// IsTransient 判断错误是否值得原样重试:流卡住、限流、5xx/过载、连接中途断开。
// 调用方取消或超时、上下文超限、输出超限、鉴权/参数错误等返回 false。
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrStreamStalled) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	switch ClassifyError(err) {
	case ErrorRateLimit:
		return true
	case ErrorContextOverflow, ErrorMaxOutput:
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, prefix := range []string{"status 5", "http 5"} {
		if i := strings.Index(msg, prefix); i >= 0 {
			code := msg[i+len(prefix)-1:]
			if len(code) >= 3 && isDigits(code[:3]) && (len(code) == 3 || code[3] < '0' || code[3] > '9') {
				return true
			}
		}
	}
	for _, k := range []string{
		"overloaded", "connection reset", "broken pipe", "unexpected eof",
		"server_error", "internal server error", "service unavailable", "bad gateway", "gateway timeout",
	} {
		if strings.Contains(msg, k) {
			return true
		}
	}
	return false
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
