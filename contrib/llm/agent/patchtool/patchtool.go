// Package patchtool 提供带统一 diff 审批预览的工作区文本补丁工具。
package patchtool

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/internal/workspace"
)

const (
	maxInputBytes = 1 << 20
	maxFiles      = 32
)

var parameters = json.RawMessage(`{
  "type":"object","additionalProperties":false,"required":["files"],"properties":{
    "files":{"type":"array","minItems":1,"maxItems":32,"items":{
      "type":"object","additionalProperties":false,"required":["path","before","after"],"properties":{
        "path":{"type":"string","description":"工作区相对路径，使用 / 分隔"},
        "before":{"type":["string","null"],"description":"文件当前完整文本。创建文件时为 null"},
        "after":{"type":["string","null"],"description":"修改后的完整文本。删除文件时为 null"}
      }
    }}
  }
}`)

type change struct {
	Path   string
	Before *string
	After  *string
}

type stagedChange struct {
	change
	mode     fs.FileMode
	next     string
	previous string
}

// New 创建 apply_patch。workDir 必须是显式指定的工作区目录。
// 单个工具实例内的修改串行执行。路径以 os.Root 约束，修改仅接受普通文本文件。
func New(workDir string) (agent.Tool, error) {
	if workDir == "" {
		return agent.Tool{}, errors.New("patchtool: a workspace is required")
	}
	workDir, err := filepath.Abs(workDir)
	if err != nil {
		return agent.Tool{}, err
	}
	workDir, err = filepath.EvalSymlinks(workDir)
	if err != nil {
		return agent.Tool{}, err
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return agent.Tool{}, err
	}
	workspaceInfo, err := root.Stat(".")
	_ = root.Close()
	if err != nil {
		return agent.Tool{}, err
	}

	var mu sync.Mutex
	withChanges := func(ctx context.Context, args json.RawMessage, use func(*os.Root, []stagedChange) (string, error)) (string, error) {
		changes, err := decodeChanges(args)
		if err != nil {
			return "", err
		}
		mu.Lock()
		defer mu.Unlock()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		root, err := os.OpenRoot(workDir)
		if err != nil {
			return "", err
		}
		defer root.Close()
		current, err := root.Stat(".")
		if err != nil {
			return "", err
		}
		if !os.SameFile(workspaceInfo, current) {
			return "", errors.New("patchtool: workspace directory changed")
		}
		staged := make([]stagedChange, 0, len(changes))
		for _, entry := range changes {
			mode, err := verify(root, entry.Path, entry.Before)
			if err != nil {
				return "", fmt.Errorf("patchtool: %q: %w", entry.Path, err)
			}
			staged = append(staged, stagedChange{change: entry, mode: mode})
		}
		return use(root, staged)
	}

	tool := agent.Func("apply_patch", "对工作区文本文件应用结构化补丁。before 和 after 是完整文本，创建或删除时用 null 表示文件不存在。", parameters,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			return withChanges(ctx, args, func(root *os.Root, staged []stagedChange) (string, error) {
				files, err := apply(ctx, root, staged)
				if err != nil {
					return "", err
				}
				result, err := json.Marshal(struct {
					Files []string `json:"files"`
				}{Files: files})
				return string(result), err
			})
		})
	tool.Permission = agent.PermitAsk
	tool.SerialGroup = workspace.SerialGroup(workDir)
	tool.ApprovalPreview = func(ctx context.Context, args json.RawMessage) (string, error) {
		return withChanges(ctx, args, func(_ *os.Root, entries []stagedChange) (string, error) {
			var diff strings.Builder
			for _, entry := range entries {
				writeDiff(&diff, entry)
			}
			return diff.String(), nil
		})
	}
	return tool, nil
}

func decodeChanges(args json.RawMessage) ([]change, error) {
	if len(args) > maxInputBytes || !utf8.Valid(args) {
		return nil, errors.New("patchtool: patch must be valid UTF-8 and at most 1 MiB")
	}
	var input struct {
		Files []struct {
			Path   string
			Before json.RawMessage
			After  json.RawMessage
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return nil, fmt.Errorf("patchtool: invalid patch: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("patchtool: expected one patch object")
	}
	if len(input.Files) == 0 || len(input.Files) > maxFiles {
		return nil, fmt.Errorf("patchtool: expected 1 to %d files", maxFiles)
	}
	changes := make([]change, 0, len(input.Files))
	seen := make(map[string]bool, len(input.Files))
	for _, entry := range input.Files {
		name := entry.Path
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:") ||
			strings.ContainsFunc(name, unicode.IsControl) || !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, fmt.Errorf("patchtool: invalid workspace-relative path %q", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("patchtool: duplicate path %q", name)
		}
		seen[name] = true
		var before, after *string
		if json.Unmarshal(entry.Before, &before) != nil || json.Unmarshal(entry.After, &after) != nil {
			return nil, fmt.Errorf("patchtool: %q requires before and after as strings or null", name)
		}
		if before == nil && after == nil || before != nil && after != nil && *before == *after {
			return nil, fmt.Errorf("patchtool: %q has no changes", name)
		}
		for _, content := range []*string{before, after} {
			if content != nil && strings.ContainsRune(*content, 0) {
				return nil, fmt.Errorf("patchtool: %q contains binary data", name)
			}
		}
		changes = append(changes, change{Path: name, Before: before, After: after})
	}
	return changes, nil
}

func verify(root *os.Root, name string, want *string) (fs.FileMode, error) {
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return 0, err
		}
		if !info.IsDir() {
			return 0, fmt.Errorf("parent %q must be a directory without symlinks", parent)
		}
	}
	info, err := root.Lstat(name)
	if want == nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0o644, nil
		}
		if err == nil {
			return 0, errors.New("file already exists")
		}
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("expected a regular file without symlinks")
	}
	f, err := root.Open(name)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !os.SameFile(info, opened) {
		return 0, errors.New("file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(*want))+1))
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(data, []byte(*want)) {
		return 0, errors.New("file content differs from before")
	}
	return info.Mode().Perm(), nil
}

func stage(root *os.Root, name string, content *string, mode fs.FileMode) (string, error) {
	if content == nil {
		return "", nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	temp := path.Join(path.Dir(name), ".apply-patch-"+hex.EncodeToString(nonce[:]))
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, writeErr := io.WriteString(f, *content)
	if err := errors.Join(writeErr, f.Chmod(mode), f.Close()); err != nil {
		_ = root.Remove(temp)
		return "", err
	}
	return temp, nil
}

func apply(ctx context.Context, root *os.Root, changes []stagedChange) ([]string, error) {
	defer func() {
		for _, entry := range changes {
			for _, temp := range []string{entry.next, entry.previous} {
				if temp != "" {
					_ = root.Remove(temp)
				}
			}
		}
	}()
	for i := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := &changes[i]
		var err error
		entry.next, err = stage(root, entry.Path, entry.After, entry.mode)
		if err == nil {
			entry.previous, err = stage(root, entry.Path, entry.Before, entry.mode)
		}
		if err != nil {
			return nil, fmt.Errorf("patchtool: stage %q: %w", entry.Path, err)
		}
	}

	files := make([]string, 0, len(changes))
	for i, entry := range changes {
		err := ctx.Err()
		if err == nil {
			err = install(root, entry.Path, entry.Before, entry.After, entry.next, entry.mode)
		}
		if err != nil {
			err = fmt.Errorf("patchtool: apply %q: %w", entry.Path, err)
			for j := i - 1; j >= 0; j-- {
				previous := changes[j]
				if undoErr := install(root, previous.Path, previous.After, previous.Before, previous.previous, previous.mode); undoErr != nil {
					err = errors.Join(err, fmt.Errorf("rollback %q: %w", previous.Path, undoErr))
				}
			}
			return nil, err
		}
		files = append(files, entry.Path)
	}
	return files, nil
}

func install(root *os.Root, name string, from, to *string, temp string, mode fs.FileMode) error {
	currentMode, err := verify(root, name, from)
	if err != nil {
		return err
	}
	if from != nil && currentMode != mode {
		return errors.New("file permissions changed")
	}
	switch {
	case to == nil:
		return root.Remove(name)
	case from == nil:
		return root.Link(temp, name)
	default:
		return root.Rename(temp, name)
	}
}
