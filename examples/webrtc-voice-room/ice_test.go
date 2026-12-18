package main

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/pion/turn/v5"
	pion "github.com/pion/webrtc/v4"

	"github.com/rushteam/beauty/pkg/media/webrtc/sfu"
)

// 使用 welcome 中的临时凭证，通过仅有 TCP 入口的 TURN 建立实际的 ICE 连接。
func TestVoiceRoomTURNRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	const secret = "voice-room-turn-test-secret"
	relay, err := turn.NewServer(turn.ServerConfig{
		Realm:       "voice-room.test",
		AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil),
		ListenerConfigs: []turn.ListenerConfig{{
			Listener: listener,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1",
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	env := map[string]string{
		"VOICE_ROOM_ICE_UDP_ADDR":     "127.0.0.1:0",
		"VOICE_ROOM_BROWSER_ICE_URLS": "turn:" + listener.Addr().String() + "?transport=tcp",
		"VOICE_ROOM_TURN_SECRET":      secret,
	}
	getenv := func(key string) string { return env[key] }
	api, stop, err := newVoiceAPI(getenv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	rooms := newVoiceRooms(api, time.Minute)
	t.Cleanup(rooms.expiry.Stop)
	rooms.ice, err = loadVoiceICE(api, getenv)
	if err != nil {
		t.Fatal(err)
	}
	roomID, token := rooms.create()
	signals := make(chan sfu.Message, 16)
	link, welcome, failure, err := rooms.join(roomID, token, func(m sfu.Message) error {
		select {
		case signals <- m:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil || failure != "" {
		t.Fatalf("join: %s %v", failure, err)
	}
	t.Cleanup(func() { _ = link.peer.Close() })
	if len(welcome.ICEServers) != 1 {
		t.Fatalf("want one TURN server, got %d", len(welcome.ICEServers))
	}
	server := welcome.ICEServers[0]
	pc, err := pion.NewPeerConnection(pion.Configuration{
		ICETransportPolicy: pion.ICETransportPolicyRelay,
		ICEServers: []pion.ICEServer{{
			URLs: server.URLs, Username: server.Username, Credential: server.Credential,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	audio, err := pc.AddTransceiverFromKind(pion.RTPCodecTypeAudio)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		t.Fatal("TURN candidate gathering timed out")
	}
	data, err := json.Marshal(pc.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := link.peer.HandleSignal(sfu.Message{Event: sfu.EventOffer, Data: data}); err != nil {
		t.Fatal(err)
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case m := <-signals:
			switch m.Event {
			case sfu.EventAnswer:
				var sdp string
				if err := json.Unmarshal(m.Data, &sdp); err != nil {
					t.Fatal(err)
				}
				if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: sdp}); err != nil {
					t.Fatal(err)
				}
			case sfu.EventCandidate:
				var candidate pion.ICECandidateInit
				if err := json.Unmarshal(m.Data, &candidate); err != nil {
					t.Fatal(err)
				}
				if err := pc.AddICECandidate(candidate); err != nil {
					t.Fatal(err)
				}
			}
		case <-tick.C:
			if pc.ConnectionState() != pion.PeerConnectionStateConnected {
				continue
			}
			pair, err := audio.Sender().Transport().ICETransport().GetSelectedCandidatePair()
			if err != nil || pair == nil || pair.Local.Typ != pion.ICECandidateTypeRelay {
				t.Fatalf("expected selected TURN pair, got %v (err=%v)", pair, err)
			}
			return
		case <-ctx.Done():
			t.Fatal("voice connection through TCP TURN timed out")
		}
	}
}
