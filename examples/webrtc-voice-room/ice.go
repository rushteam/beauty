package main

import (
	"crypto/hmac"
	"crypto/sha1" // coturn 的 TURN REST 凭证签名算法。
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	pion "github.com/pion/webrtc/v4"

	"github.com/rushteam/beauty/pkg/media/webrtc"
)

func newVoiceAPI(getenv func(string) string) (*pion.API, func(), error) {
	var settings pion.SettingEngine
	addr := getenv("VOICE_ROOM_ICE_UDP_ADDR")
	if public := getenv("VOICE_ROOM_ICE_PUBLIC_IP"); public != "" {
		ip, err := netip.ParseAddr(public)
		if err != nil || !ip.IsGlobalUnicast() || ip.Zone() != "" || addr == "" {
			return nil, nil, fmt.Errorf("VOICE_ROOM_ICE_PUBLIC_IP requires a unicast IP and VOICE_ROOM_ICE_UDP_ADDR")
		}
		if err := settings.SetICEAddressRewriteRules(pion.ICEAddressRewriteRule{
			External: []string{ip.String()}, Mode: pion.ICEAddressRewriteReplace,
			AsCandidateType: pion.ICECandidateTypeHost,
		}); err != nil {
			return nil, nil, fmt.Errorf("VOICE_ROOM_ICE_PUBLIC_IP: %w", err)
		}
	}
	stop := func() {}
	if addr != "" {
		udpAddr, err := net.ResolveUDPAddr("udp", addr)
		if err != nil {
			return nil, nil, fmt.Errorf("VOICE_ROOM_ICE_UDP_ADDR: %w", err)
		}
		mux, err := listenICEMux(udpAddr)
		if err != nil {
			return nil, nil, fmt.Errorf("VOICE_ROOM_ICE_UDP_ADDR: %w", err)
		}
		settings.SetIncludeLoopbackCandidate(udpAddr.IP.IsLoopback())
		settings.SetICEUDPMux(mux)
		stop = func() { _ = mux.Close() }
	}
	api, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	if err != nil {
		stop()
		return nil, nil, err
	}
	return api, stop, nil
}

func listenICEMux(addr *net.UDPAddr) (ice.UDPMux, error) {
	if addr.IP == nil {
		return ice.NewMultiUDPMuxFromPort(addr.Port)
	}
	if addr.IP.IsUnspecified() {
		network := ice.NetworkTypeUDP6
		if addr.IP.To4() != nil {
			network = ice.NetworkTypeUDP4
		}
		return ice.NewMultiUDPMuxFromPort(addr.Port, ice.UDPMuxFromPortWithNetworks(network))
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}
	return pion.NewICEUDPMux(nil, conn), nil
}

type voiceICE struct {
	server     []pion.ICEServer
	stunURLs   []string
	turnURLs   []string
	turnSecret string
	turnTTL    time.Duration
}

type browserICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

func loadVoiceICE(api *pion.API, getenv func(string) string) (voiceICE, error) {
	cfg := voiceICE{
		turnSecret: getenv("VOICE_ROOM_TURN_SECRET"),
		turnTTL:    24 * time.Hour,
	}
	if raw := getenv("VOICE_ROOM_SFU_ICE_SERVERS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.server); err != nil {
			return voiceICE{}, fmt.Errorf("VOICE_ROOM_SFU_ICE_SERVERS: invalid ICE server JSON")
		}
		pc, err := api.NewPeerConnection(pion.Configuration{ICEServers: cfg.server})
		if err != nil {
			return voiceICE{}, fmt.Errorf("VOICE_ROOM_SFU_ICE_SERVERS: invalid ICE server")
		}
		_ = pc.Close()
	}
	if raw := getenv("VOICE_ROOM_TURN_TTL"); raw != "" {
		ttl, err := time.ParseDuration(raw)
		if err != nil || ttl < time.Minute {
			return voiceICE{}, fmt.Errorf("VOICE_ROOM_TURN_TTL: expected a duration of at least one minute")
		}
		cfg.turnTTL = ttl
	}
	for raw := range strings.SplitSeq(getenv("VOICE_ROOM_BROWSER_ICE_URLS"), ",") {
		url := strings.TrimSpace(raw)
		if url == "" {
			continue
		}
		uri, err := stun.ParseURI(url)
		if err != nil {
			return voiceICE{}, fmt.Errorf("VOICE_ROOM_BROWSER_ICE_URLS: invalid STUN or TURN URL")
		}
		switch uri.Scheme {
		case stun.SchemeTypeSTUN, stun.SchemeTypeSTUNS:
			cfg.stunURLs = append(cfg.stunURLs, url)
		case stun.SchemeTypeTURN, stun.SchemeTypeTURNS:
			cfg.turnURLs = append(cfg.turnURLs, url)
		}
	}
	if len(cfg.turnURLs) > 0 && cfg.turnSecret == "" {
		return voiceICE{}, fmt.Errorf("VOICE_ROOM_TURN_SECRET is required for browser TURN URLs")
	}
	return cfg, nil
}

func (c voiceICE) browserServers(now time.Time, memberID string) []browserICEServer {
	var servers []browserICEServer
	if len(c.stunURLs) > 0 {
		servers = append(servers, browserICEServer{URLs: c.stunURLs})
	}
	if len(c.turnURLs) > 0 {
		username := fmt.Sprintf("%d:%s", now.Add(c.turnTTL).Unix(), memberID)
		mac := hmac.New(sha1.New, []byte(c.turnSecret))
		mac.Write([]byte(username))
		servers = append(servers, browserICEServer{
			URLs: c.turnURLs, Username: username,
			Credential: base64.StdEncoding.EncodeToString(mac.Sum(nil)),
		})
	}
	return servers
}
