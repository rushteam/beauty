package agent

import (
	"bytes"
	"encoding/json"

	"github.com/rushteam/beauty/contrib/llm/schema"
)

const defaultOutputRetries = 2

// outputRetryLimit 返回输出校验失败时允许的重试次数。
func (r *Runner) outputRetryLimit() int {
	switch {
	case r.OutputRetries < 0:
		return 0
	case r.OutputRetries == 0:
		return defaultOutputRetries
	default:
		return r.OutputRetries
	}
}

// checkOutput 校验终态文本是否符合 OutputSchema;未设置时总是通过。
func (r *Runner) checkOutput(content string) error {
	if len(r.OutputSchema) == 0 {
		return nil
	}
	return schema.Validate(r.OutputSchema, json.RawMessage(stripJSONFence(content)))
}

// stripJSONFence 去掉模型常见的外层 ```json ... ``` 包裹。
func stripJSONFence(s string) string {
	t := bytes.TrimSpace([]byte(s))
	if !bytes.HasPrefix(t, []byte("```")) {
		return string(t)
	}
	nl := bytes.IndexByte(t, '\n')
	if nl < 0 {
		return string(t)
	}
	body := bytes.TrimSpace(t[nl+1:])
	body = bytes.TrimSuffix(body, []byte("```"))
	return string(bytes.TrimSpace(body))
}
