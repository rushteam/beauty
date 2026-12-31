// Package terminal 提供可选的终端状态和热重载恢复提示。只写交互式 stderr。
package terminal

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

var tokenFormat = regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)

type Reporter struct {
	out    io.Writer
	status bool
	token  string
}

func New(status, resume bool) Reporter {
	if (!status && !resume) || !term.IsTerminal(int(os.Stderr.Fd())) {
		return Reporter{}
	}
	r := Reporter{out: os.Stderr, status: status}
	if resume {
		r.token = os.Getenv("OSC7577_TOKEN")
	}
	return r
}

// ChildEnv 避免将终端凭据和控制端凭据传给构建工具或被启动的服务。
func ChildEnv() []string {
	env := os.Environ()
	out := env[:0]
	for _, v := range env {
		if !strings.HasPrefix(v, "OSC7577_TOKEN=") && !strings.HasPrefix(v, "BEAUTY_CTL_TOKEN=") {
			out = append(out, v)
		}
	}
	return out
}

func encode(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func (r Reporter) Status(state, msg string) {
	if !r.status {
		return
	}
	switch state {
	case "working", "idle", "done", "error", "clear":
	default:
		return
	}
	if !utf8.ValidString(msg) || strings.IndexFunc(msg, unicode.IsControl) >= 0 || len(msg) > 256 {
		return
	}
	body := "state=" + state
	if state != "clear" {
		body += ":app=beauty:msg=" + encode(msg)
	}
	fmt.Fprintf(r.out, "\x1b]7501;%s\x1b\\", body)
}

// Resume 仅保存固定的 dev 命令，不复制原始 argv 或环境变量。
func (r Reporter) Resume() func() {
	if !tokenFormat.MatchString(r.token) {
		return func() {}
	}
	cwd, err := os.Getwd()
	if err != nil || !utf8.ValidString(cwd) || strings.IndexFunc(cwd, unicode.IsControl) >= 0 || len(cwd) > 2048 {
		return func() {}
	}
	args := []string{"beauty", "dev", "--watch", "--resume"}
	if r.status {
		args = append(args, "--status")
	}
	for i := range args {
		args[i] = encode(args[i])
	}
	r.send("argv=" + strings.Join(args, ",") + ":cwd=" + encode(cwd))
	return func() { r.send("clear=1") }
}
func (r Reporter) send(data string) {
	body := fmt.Sprintf("pid=%d:time=%d:%s", os.Getpid(), time.Now().Unix(), data)
	mac := sha256.Sum256([]byte(body + ":" + r.token))
	fmt.Fprintf(r.out, "\x1b]7577;%s:mac=%x\x1b\\", body, mac)
}
