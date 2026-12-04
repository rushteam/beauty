package rlm

import (
	"context"
	"encoding/json"

	"github.com/rushteam/beauty/contrib/llm/agent"
)

// Tool 把 Agent 包装成 agent.Tool:上层 agent 可以调用它来"用代码推理一段长文本"。
// 工具参数为 {question, input};返回值是 Answer。
func (a *Agent) Tool(name, description string) agent.Tool {
	params := json.RawMessage(`{"type":"object","properties":{` +
		`"question":{"type":"string","description":"要回答的问题"},` +
		`"input":{"type":"string","description":"待分析的长文本"}},` +
		`"required":["question","input"]}`)
	return agent.Func(name, description, params, func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Question string `json:"question"`
			Input    string `json:"input"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", err
		}
		res, err := a.Run(ctx, in.Question, in.Input)
		if err != nil {
			return "", err
		}
		return res.Answer, nil
	})
}
