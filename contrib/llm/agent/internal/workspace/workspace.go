// Package workspace 统一工作区工具使用的串行组名称。
package workspace

import "path/filepath"

// SerialGroup 返回目录对应的串行组，并在目录存在时解析符号链接。
func SerialGroup(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return "workspace:" + abs
}
