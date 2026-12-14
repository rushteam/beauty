package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/rushteam/beauty/pkg/media/webrtc"
	"github.com/rushteam/beauty/pkg/media/webrtc/sfu"
)

func TestRoomLifecycle(t *testing.T) {
	rooms := testRooms(t)
	server := httptest.NewServer(rooms.handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/rooms", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var created struct {
		RoomID string `json:"roomId"`
		Token  string `json:"token"`
	}
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create room: %s", response.Status)
	}
	if err := json.NewDecoder(response.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}

	dial := func(token string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/"+created.RoomID, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		if err := wsjson.Write(ctx, conn, map[string]string{"event": "join", "token": token}); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	read := func(conn *websocket.Conn, event string, data any) {
		t.Helper()
		var m sfu.Message
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			t.Fatalf("read %s: %v", event, err)
		}
		if m.Event != event {
			t.Fatalf("event = %q, want %q", m.Event, event)
		}
		if data != nil {
			if err := json.Unmarshal(m.Data, data); err != nil {
				t.Fatal(err)
			}
		}
	}
	send := func(conn *websocket.Conn, event string) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, sfu.Message{Event: event}); err != nil {
			t.Fatal(err)
		}
	}

	owner := dial(created.Token)
	var host, bob, rejoined roomWelcome
	read(owner, "welcome", &host)
	guest := dial("")
	read(guest, "welcome", &bob)

	var members []memberView
	read(owner, "room.snapshot", &members)
	if len(members) != 2 || members[0].ID != host.ID || !members[0].Owner ||
		members[1].ID != bob.ID || !members[1].Online || members[1].StreamID == "" ||
		members[0].StreamID == members[1].StreamID || members[1].StreamID != bob.Members[1].StreamID {
		t.Fatalf("members after join = %+v", members)
	}
	guestStream := members[1].StreamID

	send(guest, "close")
	_ = guest.CloseNow()
	read(owner, "room.snapshot", &members)
	if len(members) != 2 || members[1].Online || members[1].StreamID != "" {
		t.Fatalf("members after disconnect = %+v", members)
	}

	guest = dial(bob.Token)
	read(guest, "welcome", &rejoined)
	read(owner, "room.snapshot", &members)
	if rejoined.ID != bob.ID || len(members) != 2 || members[1].ID != bob.ID ||
		!members[1].Online || members[1].StreamID == "" || members[1].StreamID == guestStream ||
		members[1] != rejoined.Members[1] {
		t.Fatalf("members after reconnect = %+v; guest sees %+v", members, rejoined.Members)
	}

	send(guest, "leave")
	read(guest, "session.left", nil)
	read(owner, "room.snapshot", &members)
	if len(members) != 1 || members[0].ID != host.ID {
		t.Fatalf("members after leave = %+v", members)
	}
	read(dial(bob.Token), "session.expired", nil)

	guest = dial("")
	read(guest, "welcome", &bob)
	read(owner, "room.snapshot", &members)
	send(owner, "close")
	// 服务端可能已关闭套接字，重复请求只需确认结果仍是同一次关房。
	_ = wsjson.Write(ctx, owner, sfu.Message{Event: "close"})
	read(owner, "room.closed", nil)
	read(guest, "room.closed", nil)
	read(dial(""), "room.unavailable", nil)
}

func TestStaleExpiryAfterReconnect(t *testing.T) {
	rooms := testRooms(t)
	roomID, token := rooms.create()
	send := func(sfu.Message) error { return nil }
	join := func() *roomLink {
		t.Helper()
		link, _, failure, err := rooms.join(roomID, token, send)
		if failure != "" || err != nil {
			t.Fatalf("join returned %q, %v", failure, err)
		}
		t.Cleanup(func() { _ = link.peer.Close() })
		return link
	}

	old := join()
	now := join()
	rooms.disconnect(old)
	rooms.leave(old, true)
	rooms.mu.Lock()
	stillOnline := rooms.active(now)
	rooms.mu.Unlock()
	if !stillOnline {
		t.Fatal("old connection changed the current session")
	}

	currentGeneration := now.member.generation
	rooms.disconnect(now)
	rooms.expire(now.room, now.member, currentGeneration-1)
	rooms.mu.Lock()
	retained := rooms.rooms[roomID] == now.room
	rooms.mu.Unlock()
	if !retained {
		t.Fatal("old expiry closed the room during the new connection's grace period")
	}

	rooms.expire(now.room, now.member, currentGeneration)
	rooms.mu.Lock()
	_, retained = rooms.rooms[roomID]
	rooms.mu.Unlock()
	if retained {
		t.Fatal("current owner expiry should close the room")
	}
}

func testRooms(t *testing.T) *voiceRooms {
	t.Helper()
	api, err := webrtc.NewAPI()
	if err != nil {
		t.Fatal(err)
	}
	rooms := newVoiceRooms(api, time.Minute)
	t.Cleanup(rooms.expiry.Stop)
	return rooms
}
