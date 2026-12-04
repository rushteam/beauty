package llm

import (
	"context"
	"fmt"
	"iter"
	"sync"
)

// BudgetPool 是可嵌套的 token 预算,用于 run ⊂ session ⊂ 租户 这类层级限额。
//
// 一次模型调用的用量会同时计入它的所有祖先;发起前,链上任一节点已耗尽就直接返回
// ErrBudgetExceeded(错误文本里带出是哪一层)。Max<=0 的节点不限额,只统计用量。
// 整棵树共用一把锁,保证检查与计入之间不会被其他并发调用插入。
//
// 与 Budget(单 client 的累计上限)互补:Budget 管单个 client,BudgetPool 管层级。
type BudgetPool struct {
	mu     *sync.Mutex
	parent *BudgetPool
	name   string
	max    int64
	used   int64 // 受 mu 保护
}

// NewBudgetPool 创建根预算。name 只用于错误信息。
func NewBudgetPool(name string, maxTokens int64) *BudgetPool {
	return &BudgetPool{mu: &sync.Mutex{}, name: name, max: maxTokens}
}

// Child 在 p 下创建子预算。子预算的用量同时计入 p 及其祖先。
func (p *BudgetPool) Child(name string, maxTokens int64) *BudgetPool {
	return &BudgetPool{mu: p.mu, parent: p, name: name, max: maxTokens}
}

// Name 返回节点名。
func (p *BudgetPool) Name() string { return p.name }

// Used 返回本节点已消耗的 token 数(包含所有子节点的用量)。
func (p *BudgetPool) Used() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.used
}

// Remaining 返回从本节点到根的最小剩余额度;全部不限额时返回 -1。
func (p *BudgetPool) Remaining() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	rem := int64(-1)
	for n := p; n != nil; n = n.parent {
		if n.max <= 0 {
			continue
		}
		left := max(n.max-n.used, 0)
		if rem < 0 || left < rem {
			rem = left
		}
	}
	return rem
}

// admit 检查链上每个节点是否还有额度。调用方持有 mu。
func (p *BudgetPool) admit() error {
	for n := p; n != nil; n = n.parent {
		if n.max > 0 && n.used >= n.max {
			return fmt.Errorf("%w: %s (used %d of %d)", ErrBudgetExceeded, n.name, n.used, n.max)
		}
	}
	return nil
}

// charge 把用量计入链上每个节点。调用方持有 mu。
func (p *BudgetPool) charge(tokens int64) {
	for n := p; n != nil; n = n.parent {
		n.used += tokens
	}
}

// WithBudgetPool 返回受 p 限制的 Client。每次调用前检查整条链,调用后把用量计入整条链。
// 超限的那次调用会返回它自己的响应以及 ErrBudgetExceeded,与 Budget 的行为一致。
func WithBudgetPool(c Client, p *BudgetPool) Client {
	return &poolClient{c: c, p: p}
}

type poolClient struct {
	c Client
	p *BudgetPool
}

func tokensOf(u Usage) int64 { return int64(u.InputTokens + u.OutputTokens) }

func (pc *poolClient) Generate(ctx context.Context, req Request) (*Response, error) {
	pc.p.mu.Lock()
	err := pc.p.admit()
	pc.p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	resp, err := pc.c.Generate(ctx, req)
	if err != nil {
		return resp, err
	}
	pc.p.mu.Lock()
	pc.p.charge(tokensOf(resp.Usage))
	chargeErr := pc.p.admit()
	pc.p.mu.Unlock()
	return resp, chargeErr
}

func (pc *poolClient) Stream(ctx context.Context, req Request) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		pc.p.mu.Lock()
		err := pc.p.admit()
		pc.p.mu.Unlock()
		if err != nil {
			yield(Chunk{}, err)
			return
		}
		for chunk, err := range pc.c.Stream(ctx, req) {
			if err != nil {
				yield(chunk, err)
				return
			}
			if chunk.Usage != nil {
				pc.p.mu.Lock()
				pc.p.charge(tokensOf(*chunk.Usage))
				admitErr := pc.p.admit()
				pc.p.mu.Unlock()
				if admitErr != nil {
					yield(Chunk{}, admitErr)
					return
				}
			}
			if !yield(chunk, nil) {
				return
			}
		}
	}
}
