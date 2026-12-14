// webrtc-voice-room 演示多人语音、成员快照与房间生命周期。
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/rushteam/beauty"
	"github.com/rushteam/beauty/pkg/media/webrtc"
	"github.com/rushteam/beauty/pkg/media/webrtc/sfu"
	"github.com/rushteam/beauty/pkg/service/webserver"
	"github.com/rushteam/beauty/pkg/transport/ws"
)

//go:embed index.html
var pageHTML []byte

func main() {
	api, err := webrtc.NewAPI()
	if err != nil {
		panic(err)
	}
	rooms := newVoiceRooms(api, 30*time.Second)
	defer rooms.expiry.Stop()
	app := beauty.New(
		beauty.WithWebServer(":8080", rooms.handler(), webserver.WithServiceName("voice-room")),
	)
	if err := app.Start(context.Background()); err != nil {
		panic(err)
	}
}

func (s *voiceRooms) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(pageHTML)
	})
	mux.HandleFunc("POST /api/rooms", func(w http.ResponseWriter, _ *http.Request) {
		roomID, token := s.create()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(struct {
			RoomID string `json:"roomId"`
			Token  string `json:"token"`
		}{roomID, token})
	})
	mux.Handle("GET /ws/{room}", ws.Handler(s.signal, ws.WithPingInterval(10*time.Second)))
	return mux
}

func (s *voiceRooms) signal(r *http.Request, c *ws.Conn) error {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	send := func(m sfu.Message) error {
		wctx, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		return c.WriteJSON(wctx, m)
	}

	var hello struct {
		Event string `json:"event"`
		Token string `json:"token"`
	}
	hctx, stop := context.WithTimeout(ctx, 5*time.Second)
	err := c.ReadJSON(hctx, &hello)
	stop()
	if err != nil || hello.Event != "join" {
		return nil
	}

	link, welcome, failure, err := s.join(r.PathValue("room"), hello.Token, send)
	if err != nil {
		return err
	}
	if failure != "" {
		return send(sfu.Message{Event: failure})
	}
	defer s.disconnect(link)
	defer link.peer.Close()
	if err := send(roomMessage("welcome", welcome)); err != nil {
		return err
	}

	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case update := <-link.updates:
				if err := send(update); err != nil || update.Event != "room.snapshot" {
					return
				}
			}
		}
	}()

	for {
		var m sfu.Message
		if err := c.ReadJSON(ctx, &m); err != nil {
			return nil
		}
		switch m.Event {
		case "leave", "close":
			s.leave(link, m.Event == "close")
		default:
			if err := link.peer.HandleSignal(m); err != nil {
				slog.Debug("voice-room: handle signal", "peer", link.member.id, "event", m.Event, "err", err)
			}
		}
	}
}

func roomMessage(event string, data any) sfu.Message {
	raw, _ := json.Marshal(data) // 数据只含示例协议的结构体与标量。
	return sfu.Message{Event: event, Data: raw}
}
