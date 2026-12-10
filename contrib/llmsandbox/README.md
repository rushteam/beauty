# llmsandbox

`llmsandbox` 为 `shelltool.New` 和 `shelltool.NewJobs` 提供操作系统工作区隔离。
它是独立的 Go 模块，通过 `Start` 方法接入。执行器负责启动、取消和回收进程，
调用方通过输出流与等待函数读取结果。原有 `shelltool.Config{Sandbox: sandbox}` 接入方式适用。

```go
sandbox, err := llmsandbox.New(llmsandbox.Config{
    Workspace: repo,
    Mode:      llmsandbox.WorkspaceWrite,
})
if err != nil {
    return err
}
cfg := shelltool.Config{WorkDir: repo, Sandbox: sandbox}
tool := shelltool.New(cfg)
jobs := shelltool.NewJobs(shelltool.JobsConfig{Config: cfg})
defer jobs.Close()
```

默认 `ReadOnly`，工作区只读。`WorkspaceWrite` 允许修改工作区。两种模式都限制宿主文件访问并隔离 IP 网络。
`WorkDir` 留空使用工作区根目录，相对路径以工作区为基准。子进程只收到固定的系统 PATH、locale 和临时目录环境。

- macOS 使用系统 `/usr/bin/sandbox-exec`。工作区之外仅允许读取常用系统运行时路径。
- Linux 需要支持用户命名空间和 `--disable-userns` 的 bubblewrap。执行环境挂载系统运行时目录、工作区和独立的临时目录。工作区内应避免挂载宿主服务的 Unix 套接字。[bubblewrap 手册](https://manpages.debian.org/trixie/bubblewrap/bwrap.1.en.html)
- 平台、隔离程序或系统能力不可用时执行失败。命令策略和人工审批由 `shelltool` 与 Agent Runner 配置。
