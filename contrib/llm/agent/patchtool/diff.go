package patchtool

import (
	"fmt"
	"strings"
)

func writeDiff(out *strings.Builder, entry stagedChange) {
	oldName, newName := "a/"+entry.Path, "b/"+entry.Path
	var old, next []string
	if entry.Before == nil {
		oldName = "/dev/null"
	} else {
		old = splitLines(*entry.Before)
	}
	if entry.After == nil {
		newName = "/dev/null"
	} else {
		next = splitLines(*entry.After)
	}
	// 去掉不变的首尾行，保留变更间的共同上下文。
	start, endOld, endNext := 0, len(old), len(next)
	for start < endOld && start < endNext && old[start] == next[start] {
		start++
	}
	for endOld > start && endNext > start && old[endOld-1] == next[endNext-1] {
		endOld--
		endNext--
	}
	if endOld == start && endNext == start {
		fmt.Fprintf(out, "diff --git a/%s b/%s\n", entry.Path, entry.Path)
		if entry.Before == nil {
			fmt.Fprintf(out, "new file mode 100%03o\n", entry.mode)
		} else {
			fmt.Fprintf(out, "deleted file mode 100%03o\n", entry.mode)
		}
		return
	}
	fmt.Fprintf(out, "--- %s\n+++ %s\n", oldName, newName)
	left, right := endOld-start, endNext-start
	oldStart, newStart := start, start
	if left != 0 {
		oldStart++
	}
	if right != 0 {
		newStart++
	}
	fmt.Fprintf(out, "@@ -%d,%d +%d,%d @@\n", oldStart, left, newStart, right)
	writeDiffLines(out, '-', old[start:endOld])
	writeDiffLines(out, '+', next[start:endNext])
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func writeDiffLines(out *strings.Builder, sign byte, lines []string) {
	for _, line := range lines {
		out.WriteByte(sign)
		out.WriteString(line)
		if !strings.HasSuffix(line, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
}
