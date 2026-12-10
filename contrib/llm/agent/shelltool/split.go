package shelltool

import "strings"

// splitCommand 按未加引号的控制操作符(&& || | |& ; & 换行)把命令切成子命令。
// opaque 为 true 表示命令里有无法按文本判定的结构:命令替换($(...)、反引号)、
// 进程替换、子 shell 括号、指向非 /dev/null 的重定向、未闭合的引号等。
// 这类命令的允许规则不生效,只能由拒绝规则或默认策略判定。
func splitCommand(cmd string) (segments []string, opaque bool) {
	var (
		cur    strings.Builder
		single bool // 单引号内:一切按字面
		double bool // 双引号内:$( 与反引号仍是命令替换
	)
	flush := func() {
		if s := strings.Trim(cur.String(), " \t"); s != "" {
			segments = append(segments, s)
		}
		cur.Reset()
	}

	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case single:
			if c == '\'' {
				single = false
			}
			cur.WriteByte(c)
			continue
		case c == '\\':
			cur.WriteByte(c)
			if i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
			}
			continue
		case c == '`':
			opaque = true
		case c == '$' && i+1 < len(cmd) && cmd[i+1] == '(':
			opaque = true
		case double:
			if c == '"' {
				double = false
			}
			cur.WriteByte(c)
			continue
		}

		switch c {
		case '\'':
			single = true
		case '"':
			double = true
		case '(', ')':
			opaque = true
		case '\n', ';':
			flush()
			continue
		case '|':
			flush()
			if i+1 < len(cmd) && (cmd[i+1] == '|' || cmd[i+1] == '&') {
				i++
			}
			continue
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				flush()
				i++
				continue
			}
			if i+1 < len(cmd) && cmd[i+1] == '>' { // &> 重定向
				n, safe := scanRedirect(cmd, i+1)
				if !safe {
					opaque = true
				}
				cur.WriteString(cmd[i:n])
				i = n - 1
				continue
			}
			if i > 0 && cmd[i-1] == '>' { // >& 已在重定向里处理,这里兜底
				break
			}
			flush() // 后台执行 &
			continue
		case '>', '<':
			n, safe := scanRedirect(cmd, i)
			if !safe {
				opaque = true
			}
			cur.WriteString(cmd[i:n])
			i = n - 1
			continue
		}
		cur.WriteByte(c)
	}
	if single || double {
		opaque = true
	}
	flush()
	return segments, opaque
}

// scanRedirect 从 cmd[i](为 '>' 或 '<')解析一个重定向,返回其结束位置与是否安全。
// 安全的只有 fd 合并(2>&1、>&2)和指向 /dev/null 的重定向;here-doc、进程替换、
// 写文件等都视为不安全。
func scanRedirect(cmd string, i int) (end int, safe bool) {
	op := cmd[i]
	j := i + 1
	if j < len(cmd) && cmd[j] == op { // >> 或 <<
		if op == '<' {
			return j + 1, false // here-doc / here-string
		}
		j++
	}
	if j < len(cmd) && cmd[j] == '(' {
		return j + 1, false // 进程替换 <( ) >( )
	}
	if j < len(cmd) && cmd[j] == '&' {
		j++
		k := j
		for k < len(cmd) && (cmd[k] >= '0' && cmd[k] <= '9' || cmd[k] == '-') {
			k++
		}
		return k, k > j
	}
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	k := j
	for k < len(cmd) && !strings.ContainsRune(" \t\n;&|<>()", rune(cmd[k])) {
		k++
	}
	return k, cmd[j:k] == "/dev/null"
}
