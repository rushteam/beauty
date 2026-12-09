package skills_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/skills"
)

// writeSkill 在 root 下造一个技能目录(SKILL.md + 可选 references/scripts 文件)。
func writeSkill(t *testing.T, root, name, front, body string, refs, scripts map[string]string) {
	t.Helper()
	dir := filepath.Join(root, name)
	mustMkdir(t, dir)
	mustWrite(t, filepath.Join(dir, "SKILL.md"), "---\n"+front+"\n---\n"+body)
	if len(refs) > 0 {
		mustMkdir(t, filepath.Join(dir, "references"))
		for fn, c := range refs {
			mustWrite(t, filepath.Join(dir, "references", fn), c)
		}
	}
	if len(scripts) > 0 {
		mustMkdir(t, filepath.Join(dir, "scripts"))
		for fn, c := range scripts {
			p := filepath.Join(dir, "scripts", fn)
			mustWrite(t, p, c)
			_ = os.Chmod(p, 0o755)
		}
	}
}

func mustMkdir(t *testing.T, d string) {
	t.Helper()
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
}
func mustWrite(t *testing.T, p, c string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("工具返回非 JSON: %v (%s)", err, s)
	}
	return m
}

// toolByName 从 Skills.Tools() 找指定工具。
func toolByName(t *testing.T, sk *skills.Skills, name string) func(context.Context, json.RawMessage) (string, error) {
	t.Helper()
	for _, tl := range sk.Tools() {
		if tl.Def.Name == name {
			return tl.Call
		}
	}
	t.Fatalf("未找到工具 %s", name)
	return nil
}

func loadOne(t *testing.T) *skills.Skills {
	t.Helper()
	root := t.TempDir()
	writeSkill(t, root, "greeter",
		"name: greeter\ndescription: 打招呼技能\nlicense: MIT\nallowed-tools: [Read, Bash]",
		"# Greeter\n按用户语言问候。",
		map[string]string{"notes.md": "参考:中文用你好"},
		map[string]string{"hello.sh": "#!/bin/sh\necho hi-from-script"},
	)
	sk, err := skills.Load(skills.LocalSkills{Dir: root})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return sk
}

func TestLoad_ParsesSkill(t *testing.T) {
	sk := loadOne(t)
	got, ok := sk.Get("greeter")
	if !ok {
		t.Fatal("未加载 greeter")
	}
	if got.Description != "打招呼技能" || got.License != "MIT" {
		t.Fatalf("skill = %+v", got)
	}
	if !strings.Contains(got.Instructions, "按用户语言问候") {
		t.Fatalf("正文 = %q", got.Instructions)
	}
	if len(got.AllowedTools) != 2 || got.AllowedTools[0] != "Read" {
		t.Fatalf("allowed-tools = %v", got.AllowedTools)
	}
	if len(got.Scripts) != 1 || got.Scripts[0] != "hello.sh" || len(got.References) != 1 {
		t.Fatalf("scripts=%v references=%v", got.Scripts, got.References)
	}
}

func TestSystemPrompt_CatalogOnly(t *testing.T) {
	sk := loadOne(t)
	p := sk.SystemPrompt()
	if !strings.Contains(p, "greeter") || !strings.Contains(p, "打招呼技能") {
		t.Fatalf("目录应含名字+描述: %s", p)
	}
	if !strings.Contains(p, "<available_skills>") {
		t.Fatal("应使用 available_skills 标签")
	}
	if !strings.Contains(p, "<location>") {
		t.Fatal("应包含 location/path")
	}
	if !strings.Contains(p, "get_skill_instructions") {
		t.Fatal("应说明用元工具访问")
	}
	// 渐进式披露:目录里不应泄露正文,也不再塞 scripts/references 清单。
	if strings.Contains(p, "按用户语言问候") {
		t.Fatal("system prompt 不应包含技能正文")
	}
	if strings.Contains(p, "<scripts>") || strings.Contains(p, "hello.sh") {
		t.Fatal("system prompt 不应再列 scripts/references(进一步省上下文)")
	}
}

func TestSystemPrompt_DisableModelInvocation(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "public",
		"name: public\ndescription: 可见技能",
		"# Public\n公开正文",
		nil, nil)
	writeSkill(t, root, "private",
		"name: private\ndescription: 仅斜杠\ndisable-model-invocation: true",
		"# Private\n私有正文勿进目录",
		nil, nil)
	sk, err := skills.Load(skills.LocalSkills{Dir: root})
	if err != nil {
		t.Fatal(err)
	}

	p := sk.SystemPrompt()
	if !strings.Contains(p, "public") || strings.Contains(p, "private") {
		t.Fatalf("目录应只含 public: %s", p)
	}
	if strings.Contains(p, "私有正文") {
		t.Fatal("禁用模型调用的技能正文绝不可出现")
	}

	// 显式 Expand / get_skill_instructions 仍可用。
	got, ok := sk.Expand("private")
	if !ok || !strings.Contains(got.Instructions, "私有正文") {
		t.Fatalf("Expand 应仍能取到: %+v", got)
	}
	call := toolByName(t, sk, "get_skill_instructions")
	out, _ := call(context.Background(), json.RawMessage(`{"skill_name":"private"}`))
	if !strings.Contains(decode(t, out)["instructions"].(string), "私有正文") {
		t.Fatalf("工具仍应能加载: %s", out)
	}
}

func TestAsContextProvider(t *testing.T) {
	sk := loadOne(t)
	cp := sk.AsContextProvider()
	req := &llm.Request{System: "base"}
	msgs, tools, err := cp.Invoking(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("skills provider 不应注入 messages, got %d", len(msgs))
	}
	if len(tools) != 3 {
		t.Fatalf("tools = %d, want 3", len(tools))
	}
	if !strings.Contains(req.System, "base") || !strings.Contains(req.System, "greeter") {
		t.Fatalf("system = %q", req.System)
	}
}

func TestTool_GetInstructions(t *testing.T) {
	sk := loadOne(t)
	call := toolByName(t, sk, "get_skill_instructions")

	out, _ := call(context.Background(), json.RawMessage(`{"skill_name":"greeter"}`))
	m := decode(t, out)
	if !strings.Contains(m["instructions"].(string), "按用户语言问候") {
		t.Fatalf("应返回正文: %v", m)
	}

	// 不存在的技能 → error + 可用清单(不报 Go error,让模型自纠)。
	out, err := call(context.Background(), json.RawMessage(`{"skill_name":"nope"}`))
	if err != nil {
		t.Fatalf("找不到不应是 Go error: %v", err)
	}
	if decode(t, out)["error"] == nil {
		t.Fatal("应返回 error 字段")
	}
}

func TestTool_GetReference_And_Traversal(t *testing.T) {
	sk := loadOne(t)
	call := toolByName(t, sk, "get_skill_reference")

	out, _ := call(context.Background(), json.RawMessage(`{"skill_name":"greeter","reference_path":"notes.md"}`))
	if !strings.Contains(decode(t, out)["content"].(string), "你好") {
		t.Fatalf("应返回引用内容: %s", out)
	}

	// 路径穿越:不在清单内 → 拒绝。
	out, _ = call(context.Background(), json.RawMessage(`{"skill_name":"greeter","reference_path":"../SKILL.md"}`))
	if decode(t, out)["error"] == nil {
		t.Fatal("越界引用应被拒绝")
	}
}

func TestTool_GetScript_ReadAndExecGate(t *testing.T) {
	sk := loadOne(t)
	call := toolByName(t, sk, "get_skill_script")

	// 读取(默认)。
	out, _ := call(context.Background(), json.RawMessage(`{"skill_name":"greeter","script_path":"hello.sh"}`))
	if !strings.Contains(decode(t, out)["content"].(string), "hi-from-script") {
		t.Fatalf("应返回脚本内容: %s", out)
	}

	// 执行但未开启 → 被拦。
	out, _ = call(context.Background(), json.RawMessage(`{"skill_name":"greeter","script_path":"hello.sh","execute":true}`))
	if decode(t, out)["error"] == nil {
		t.Fatal("未 EnableExec 时执行应被拦")
	}

	for _, tl := range sk.Tools() {
		if tl.Def.Name == "run_skill_script" {
			t.Fatal("未 EnableExec 时不应提供 run_skill_script")
		}
	}

	// 开启后 get_skill_script 仍只读,执行走 run_skill_script。
	sk.EnableExec(30 * time.Second)
	out, _ = call(context.Background(), json.RawMessage(`{"skill_name":"greeter","script_path":"hello.sh","execute":true}`))
	if e, _ := decode(t, out)["error"].(string); !strings.Contains(e, "run_skill_script") {
		t.Fatalf("应提示改用 run_skill_script: %s", out)
	}
	out, _ = toolByName(t, sk, "run_skill_script")(context.Background(), json.RawMessage(`{"skill_name":"greeter","script_path":"hello.sh"}`))
	m := decode(t, out)
	if m["error"] != nil || !strings.Contains(m["output"].(string), "hi-from-script") {
		t.Fatalf("执行结果 = %v", m)
	}
	out, _ = toolByName(t, sk, "run_skill_script")(context.Background(), json.RawMessage(`{"skill_name":"greeter","script_path":"../SKILL.md"}`))
	if decode(t, out)["error"] == nil {
		t.Fatal("未登记的脚本不应执行")
	}
}

func TestRunScriptPermission(t *testing.T) {
	sk := loadOne(t).EnableExec(30 * time.Second)
	perm := func() agent.Permission {
		for _, tl := range sk.Tools() {
			if tl.Def.Name == "run_skill_script" {
				return tl.Permission
			}
			if tl.Permission != agent.PermitAllow {
				t.Fatalf("只读工具 %s 不应需要审批", tl.Def.Name)
			}
		}
		t.Fatal("缺少 run_skill_script")
		return 0
	}
	if perm() != agent.PermitAsk {
		t.Fatal("执行默认应需审批")
	}
	if !strings.Contains(sk.SystemPrompt(), "run_skill_script") {
		t.Fatal("目录应说明 run_skill_script")
	}
	sk.WithExecPermission(agent.PermitAllow)
	if perm() != agent.PermitAllow {
		t.Fatal("WithExecPermission 应生效")
	}
}

// 端到端:模型调用 run_skill_script → Runner 暂停待审批 → 批准后才真正执行。
func TestRunScriptNeedsApproval(t *testing.T) {
	sk := loadOne(t).EnableExec(30 * time.Second)
	var ran bool
	sk.WithScriptExecutor(func(context.Context, string, string, []string) (string, error) {
		ran = true
		return "done", nil
	})
	turns := agenttest.NewResponseBuilder().
		AddToolCall("c1", "run_skill_script", `{"skill_name":"greeter","script_path":"hello.sh","args":["x"]}`).
		NewTurn().AddText("ok").Build()
	r := agenttest.NewRunner(turns, sk.Tools()...)
	ctx := context.Background()

	out := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: "run"}}}))
	if !out.IsPaused() || len(out.Requirements) != 1 || out.Requirements[0].ToolCall.Name != "run_skill_script" {
		t.Fatalf("应暂停待审批: %s %+v", out.Status, out.Requirements)
	}
	if ran {
		t.Fatal("审批前不应执行")
	}
	out = agent.CollectOutcome(r.Continue(ctx, out.RunID, []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}}))
	if _, err := out.Final(); err != nil || !ran {
		t.Fatalf("批准后应执行: ran=%v err=%v", ran, err)
	}
}

func TestLoad_ValidationErrors(t *testing.T) {
	// 缺 description。
	root := t.TempDir()
	writeSkill(t, root, "bad", "name: bad", "body", nil, nil)
	if _, err := skills.Load(skills.LocalSkills{Dir: root}); err == nil {
		t.Fatal("缺 description 应报错")
	}

	// name 非法(大写)。
	root2 := t.TempDir()
	writeSkill(t, root2, "Bad", "name: Bad\ndescription: x", "body", nil, nil)
	if _, err := skills.Load(skills.LocalSkills{Dir: root2}); err == nil {
		t.Fatal("非法 name 应报错")
	}
}

// WithScriptExecutor:注入的执行器替换默认本地进程执行,并收到 path/cwd/args。
func TestTool_WithScriptExecutor(t *testing.T) {
	sk := loadOne(t)
	sk.EnableExec(30 * time.Second)
	var gotPath, gotCwd string
	var gotArgs []string
	sk.WithScriptExecutor(func(_ context.Context, path, cwd string, args []string) (string, error) {
		gotPath, gotCwd, gotArgs = path, cwd, args
		return "sandboxed-out", nil
	})
	call := toolByName(t, sk, "run_skill_script")
	out, _ := call(context.Background(),
		json.RawMessage(`{"skill_name":"greeter","script_path":"hello.sh","args":["a","b"]}`))
	m := decode(t, out)
	if m["error"] != nil || m["output"] != "sandboxed-out" {
		t.Fatalf("应走注入的执行器: %v", m)
	}
	if !strings.HasSuffix(gotPath, filepath.Join("scripts", "hello.sh")) {
		t.Fatalf("executor 收到的 path 不对: %q", gotPath)
	}
	if gotCwd == "" || len(gotArgs) != 2 {
		t.Fatalf("executor 应收到 cwd 与 args: cwd=%q args=%v", gotCwd, gotArgs)
	}
}

// 未设 executor 时,默认仍走本地进程(向后兼容)。
func TestTool_DefaultLocalExecUnchanged(t *testing.T) {
	sk := loadOne(t)
	sk.EnableExec(30 * time.Second)
	call := toolByName(t, sk, "run_skill_script")
	out, _ := call(context.Background(), json.RawMessage(`{"skill_name":"greeter","script_path":"hello.sh"}`))
	m := decode(t, out)
	if m["error"] != nil || !strings.Contains(m["output"].(string), "hi-from-script") {
		t.Fatalf("默认本地执行应照旧工作: %v", m)
	}
}
