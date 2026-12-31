package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rushteam/beauty/contrib/mcp"
)

func TestControlTool(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := mcp.NewServer("control", "1")
	mcp.AddControlTool(srv, mcp.Tool{Name: "app.status"}, func(ctx context.Context, name string, in json.RawMessage) (json.RawMessage, error) {
		if name != "app.status" || string(in) != "{}" {
			return nil, errors.New("sensitive")
		}
		return json.RawMessage(`{"ok":true}`), nil
	})
	client, server := sdk.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, server) }()
	sess, err := mcp.Connect(ctx, "client", client)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for _, bad := range []bool{false, true} {
		p := &sdk.CallToolParams{Name: "app.status"}
		if bad {
			p.Arguments = map[string]string{"name": "other"}
		}
		result, err := sess.CallTool(ctx, p)
		if err != nil || result.IsError != bad {
			t.Fatal(result, err)
		}
		got := result.Content[0].(*sdk.TextContent).Text
		if bad && got != "control call failed" || !bad && got != `{"ok":true}` {
			t.Fatal(got)
		}
	}
}
