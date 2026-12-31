package terminal

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestTerminal(t *testing.T) {
	var buf bytes.Buffer
	token := "dummy-token-replace-me"
	r := Reporter{out: &buf, status: true, token: token}
	r.Status("error", "bad\nmsg")
	r.Status("working", "go")
	if buf.String() != "\x1b]7501;state=working:app=beauty:msg=Z28=\x1b\\" {
		t.Fatal(buf.String())
	}
	buf.Reset()
	clear := r.Resume()
	clear()
	reports := strings.Split(buf.String(), "\x1b\\")
	if len(reports) != 3 || !strings.Contains(reports[0], "argv=YmVhdXR5,ZGV2,") || !strings.Contains(reports[1], "clear=1") || strings.Contains(buf.String(), token) {
		t.Fatal(buf.String())
	}
	for _, report := range reports[:2] {
		body, mac, _ := strings.Cut(strings.TrimPrefix(report, "\x1b]7577;"), ":mac=")
		if fmt.Sprintf("%x", sha256.Sum256([]byte(body+":"+token))) != mac {
			t.Fatal("bad MAC")
		}
	}
	buf.Reset()
	r.token = "bad"
	r.Resume()()
	if buf.Len() != 0 {
		t.Fatal("invalid token accepted")
	}
	t.Setenv("OSC7577_TOKEN", token)
	t.Setenv("BEAUTY_CTL_TOKEN", "private")
	for _, item := range ChildEnv() {
		if strings.HasPrefix(item, "OSC7577_TOKEN=") || strings.HasPrefix(item, "BEAUTY_CTL_TOKEN=") {
			t.Fatal("credentials inherited")
		}
	}
}
