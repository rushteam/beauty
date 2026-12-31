package dev

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rushteam/beauty/tools/internal/terminal"
)

// Action 开发模式入口：watch=false 时直接运行一次；watch=true 时监听 .go
// 文件变化并自动重启服务。
func Action(ctx context.Context, config string, watch bool) error {
	return Run(ctx, config, watch, terminal.Reporter{})
}

// Run 运行开发进程。watch 模式负责退出时回收独立进程组。
func Run(ctx context.Context, config string, watch bool, report terminal.Reporter) (err error) {
	if watch {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	clear := report.Resume()
	defer clear()
	defer func() {
		if ctx.Err() != nil {
			report.Status("clear", "")
		} else if err != nil {
			report.Status("error", "开发进程退出异常")
		} else {
			report.Status("done", "开发进程已结束")
		}
	}()
	if !watch {
		report.Status("working", "运行 go run")
		return runOnce(ctx, config)
	}
	return runWithWatch(ctx, config, report)
}

// runOnce 前台运行一次 `go run . -config <config>`。
func runOnce(ctx context.Context, config string) error {
	cmd := exec.CommandContext(ctx, "go", runArgs(config)...)
	cmd.Env = terminal.ChildEnv()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func runArgs(config string) []string {
	args := []string{"run", "."}
	if config != "" {
		args = append(args, "-config", config)
	}
	return args
}

// runWithWatch 监听工作目录下的 .go 变化，防抖后重启子进程。
func runWithWatch(ctx context.Context, config string, report terminal.Reporter) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()

	if err := addDirs(watcher, "."); err != nil {
		return err
	}

	fmt.Println("👀 已进入热重载模式，监听 .go 文件变化 (Ctrl+C 退出)")

	var current *exec.Cmd
	var exited <-chan error
	start := func() {
		report.Status("working", "运行 go run，监听文件变更")
		cmd := exec.Command("go", runArgs(config)...)
		cmd.Env = terminal.ChildEnv()
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Stdin = os.Stdin
		// 独立进程组，便于连同 `go run` 派生的子进程一起结束
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			report.Status("error", "启动失败，等待文件变更")
			fmt.Printf("⚠️  启动失败: %v\n", err)
			return
		}
		current = cmd
		done := make(chan error, 1)
		exited = done
		go func() { done <- cmd.Wait() }()
	}
	stop := func() {
		if current == nil || current.Process == nil {
			return
		}
		// 结束整个进程组
		_ = syscall.Kill(-current.Process.Pid, syscall.SIGKILL)
		<-exited
		exited = nil
		current = nil
	}

	start()
	defer stop()

	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	defer debounce.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-exited:
			current = nil
			exited = nil
			if err != nil {
				report.Status("error", "运行失败，等待文件变更")
			} else {
				report.Status("idle", "等待文件变更")
			}
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			reload, err := trackChange(watcher, event)
			if err != nil {
				fmt.Printf("⚠️  监听错误: %v\n", err)
			}
			if reload {
				debounce.Reset(300 * time.Millisecond)
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			fmt.Printf("⚠️  监听错误: %v\n", err)
		case <-debounce.C:
			fmt.Println("\n🔄 检测到变更，重启服务...")
			stop()
			start()
		}
	}
}

// 目录创建事件通常没有 .go 后缀。先补齐递归监听，再过滤源文件。
// 一次移动进来的目录可能已有源码，不能只等待后续文件事件。
func trackChange(w *fsnotify.Watcher, event fsnotify.Event) (bool, error) {
	if event.Has(fsnotify.Create) {
		if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
			if ignoredDir(info.Name()) {
				return false, nil
			}
			return true, addDirs(w, event.Name)
		}
	}
	return strings.HasSuffix(event.Name, ".go"), nil
}

func ignoredDir(base string) bool {
	return strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules"
}

// addDirs 递归把目录加入监听，跳过隐藏目录与常见无关目录。
func addDirs(watcher *fsnotify.Watcher, root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 忽略无法访问的路径
		}
		if !d.IsDir() {
			return nil
		}
		base := d.Name()
		if path != root && ignoredDir(base) {
			return filepath.SkipDir
		}
		return watcher.Add(path)
	})
}
