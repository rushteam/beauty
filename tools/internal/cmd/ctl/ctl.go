// Package ctl 通过独立的管理端点调用显式导出的控制方法。
package ctl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/urfave/cli/v3"
)

var namePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,127}$`)

func Command() *cli.Command {
	return &cli.Command{Name: "ctl", Usage: "查询和调用控制接口，凭据取自 BEAUTY_CTL_TOKEN", Flags: []cli.Flag{
		&cli.StringFlag{Name: "url", Value: "http://127.0.0.1:6070/control", Usage: "控制接口前缀"},
		&cli.StringFlag{Name: "socket", Usage: "通过本机 Unix socket 访问"},
	}, Commands: []*cli.Command{
		{Name: "list", Usage: "列出可调用方法", Action: action},
		{Name: "describe", ArgsUsage: "NAME", Usage: "查看方法定义", Action: action},
		{Name: "call", ArgsUsage: "NAME [JSON|-]", Usage: "调用方法，- 表示从标准输入读取 JSON", Action: action},
		{Name: "events", Usage: "读取变更通知", Flags: []cli.Flag{&cli.BoolFlag{Name: "follow", Usage: "持续读取"}}, Action: action},
	}}
}

func action(ctx context.Context, c *cli.Command) error {
	return run(ctx, c.String("url"), c.String("socket"), os.Getenv("BEAUTY_CTL_TOKEN"), c.Name, c.Args().Slice(), c.Bool("follow"), os.Stdin, os.Stdout)
}

func run(ctx context.Context, base, socket, token, op string, args []string, follow bool, in io.Reader, out io.Writer) error {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(base, "#") ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (socket != "" || net.ParseIP(u.Hostname()).IsLoopback()))) {
		return errors.New("请使用 HTTPS、本机回环 IP 或 Unix socket")
	}
	path, method := "/methods", "GET"
	var body io.Reader
	switch op {
	case "call", "describe":
		if len(args) < 1 || !namePattern.MatchString(args[0]) || len(args) > 2 || op == "describe" && len(args) != 1 {
			return errors.New("请指定方法名和合法参数")
		}
		path += "/" + args[0]
		if op == "call" {
			method = "POST"
			src := io.Reader(strings.NewReader("{}"))
			if len(args) == 2 {
				src = strings.NewReader(args[1])
				if args[1] == "-" {
					src = in
				}
			}
			b, err := io.ReadAll(io.LimitReader(src, (1<<20)+1))
			size := len(b)
			b = bytes.Trim(b, " \n\r\t")
			if err != nil || size > 1<<20 || len(b) == 0 || b[0] != '{' || !utf8.Valid(b) || !json.Valid(b) {
				return errors.New("参数须为不超过 1 MiB 的 JSON 对象")
			}
			body = bytes.NewReader(b)
		}
	case "events", "list":
		if len(args) != 0 {
			return errors.New("多余参数")
		}
		if op == "events" {
			path = "/events"
		}
	default:
		return errors.New("未知操作")
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{DialContext: dialer.DialContext, ResponseHeaderTimeout: 30 * time.Second, TLSHandshakeTimeout: 10 * time.Second}
	defer tr.CloseIdleConnections()
	if socket != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}
	}
	client := http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if op != "events" {
		client.Timeout = 35 * time.Second
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("控制接口返回 HTTP %d", resp.StatusCode)
	}
	printJSON := func(b []byte) error {
		if !utf8.Valid(b) || !json.Valid(b) {
			return errors.New("无效 JSON 响应")
		}
		return json.NewEncoder(out).Encode(json.RawMessage(b))
	}
	if op != "events" {
		b, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
		if err != nil {
			return err
		}
		if len(b) > 8<<20 {
			return errors.New("响应超过 8 MiB")
		}
		return printJSON(b)
	}
	typ, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || typ != "text/event-stream" {
		return errors.New("控制接口未返回 SSE 事件流")
	}
	return readEvents(resp.Body, follow, printJSON)
}

// readEvents 在空行时才提交整条 SSE 事件。断线时未完成的数据不能作为成功结果。
func readEvents(src io.Reader, follow bool, emit func([]byte) error) error {
	scan := bufio.NewScanner(src)
	var data []byte
	delivered := false
	for scan.Scan() {
		line := scan.Bytes()
		if len(line) == 0 {
			if len(data) == 0 {
				continue
			}
			if err := emit(data[:len(data)-1]); err != nil {
				return err
			}
			if !follow {
				return nil
			}
			delivered = true
			data = data[:0]
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		if !bytes.Equal(field, []byte("data")) {
			continue
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		if len(data)+len(value)+1 > 64<<10 {
			return errors.New("事件超过 64 KiB")
		}
		data = append(data, value...)
		data = append(data, '\n')
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if !delivered || len(data) > 0 {
		return io.ErrUnexpectedEOF
	}
	return nil
}
