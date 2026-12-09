package workflow

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// MermaidOption 配置 Workflow.Mermaid。
type MermaidOption func(*mermaidConfig)

type mermaidConfig struct {
	direction string
	cp        *Checkpoint
}

// MermaidDirection 设置布局方向:"TD"(默认,自上而下)或 "LR"(自左而右)。
func MermaidDirection(dir string) MermaidOption {
	return func(c *mermaidConfig) { c.direction = dir }
}

// MermaidHighlight 按检查点着色:已完成节点为绿色,停在人工关口的节点为黄色,
// 普通检查点里最近完成的节点(CurrentNode)为蓝色。用于在管理后台展示一次执行走到了哪里。
func MermaidHighlight(cp *Checkpoint) MermaidOption {
	return func(c *mermaidConfig) { c.cp = cp }
}

// Mermaid 把图导出为 Mermaid flowchart 文本,可直接嵌入 Markdown 的 ```mermaid 代码块。
//
// 图例:实线为直连,带标签实线为条件路由(default 为默认分支),粗线为扇出,
// 虚线 join 为扇入,虚线 rework 为失败返工;节点标签附带重试次数与最大轮数。
func (w *Workflow) Mermaid(opts ...MermaidOption) string {
	cfg := mermaidConfig{direction: "TD"}
	for _, o := range opts {
		o(&cfg)
	}

	ids := slices.Sorted(maps.Keys(w.nodes))
	alias := map[NodeID]string{StartNode: "wf_start", EndNode: "wf_end"}
	for i, id := range ids {
		alias[id] = fmt.Sprintf("n%d", i)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "flowchart %s\n", cfg.direction)
	b.WriteString("    wf_start((start))\n")
	for _, id := range ids {
		fmt.Fprintf(&b, "    %s[\"%s\"]\n", alias[id], mermaidText(nodeLabel(w.nodes[id])))
	}
	b.WriteString("    wf_end((end))\n")

	froms := slices.SortedFunc(maps.Keys(w.edges), func(a, b NodeID) int {
		if a == StartNode || b == StartNode {
			return cmp.Compare(boolInt(a != StartNode), boolInt(b != StartNode))
		}
		return cmp.Compare(a, b)
	})
	for _, from := range froms {
		for _, e := range w.edges[from] {
			switch e.Type {
			case EdgeDirect:
				fmt.Fprintf(&b, "    %s --> %s\n", alias[from], alias[e.To])
			case EdgeConditional:
				for _, key := range slices.Sorted(maps.Keys(e.RouteMap)) {
					label := key
					if label == "" {
						label = "default"
					}
					fmt.Fprintf(&b, "    %s -->|\"%s\"| %s\n", alias[from], mermaidText(label), alias[e.RouteMap[key]])
				}
			case EdgeFanOut:
				for _, t := range e.FanOut {
					fmt.Fprintf(&b, "    %s ==> %s\n", alias[from], alias[t])
				}
			case EdgeFanIn:
				fmt.Fprintf(&b, "    %s -.->|join| %s\n", alias[from], alias[e.To])
			}
		}
	}
	for _, id := range ids {
		if to := w.nodes[id].Policy.ReworkTo; to != "" {
			fmt.Fprintf(&b, "    %s -.->|rework| %s\n", alias[id], alias[to])
		}
	}

	if cp := cfg.cp; cp != nil {
		b.WriteString("    classDef done fill:#d4edda,stroke:#28a745\n")
		b.WriteString("    classDef paused fill:#fff3cd,stroke:#e0a800\n")
		b.WriteString("    classDef current fill:#cce5ff,stroke:#007bff\n")
		for _, id := range ids {
			switch {
			case cp.Interrupt != nil && id == cp.Interrupt.Node:
				fmt.Fprintf(&b, "    class %s paused\n", alias[id])
			case cp.Interrupt == nil && id == cp.CurrentNode:
				fmt.Fprintf(&b, "    class %s current\n", alias[id])
			case cp.Completed[id]:
				fmt.Fprintf(&b, "    class %s done\n", alias[id])
			}
		}
	}
	return b.String()
}

func nodeLabel(n *Node) string {
	label := string(n.ID)
	var notes []string
	if n.Policy.Retries > 0 {
		notes = append(notes, fmt.Sprintf("retry %d", n.Policy.Retries))
	}
	if n.Policy.MaxVisits > 0 {
		notes = append(notes, fmt.Sprintf("max %d", n.Policy.MaxVisits))
	}
	if len(notes) > 0 {
		label += "\n" + strings.Join(notes, " · ")
	}
	return label
}

// mermaidText 转义 Mermaid 引号字符串中的特殊字符。
func mermaidText(s string) string {
	return strings.NewReplacer(`"`, "#quot;", "\n", "<br/>", "|", "#124;").Replace(s)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
