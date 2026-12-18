package main

import (
	"context"
	"encoding/json"
	"slices"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type voiceQualityMetrics struct {
	joined           metric.Int64Counter
	restartRequested metric.Int64Counter
	connectTime      metric.Float64Histogram
	recoveryTime     metric.Float64Histogram
	rtt              metric.Float64Histogram
	jitter           metric.Float64Histogram
	jitterBuffer     metric.Float64Histogram
	loss             metric.Float64Histogram
	concealment      metric.Float64Histogram
}

func newVoiceQualityMetrics() *voiceQualityMetrics {
	meter := otel.Meter("github.com/rushteam/beauty/examples/webrtc-voice-room")
	duration := func(name string) metric.Float64Histogram {
		h, _ := meter.Float64Histogram(name, metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(.005, .01, .02, .04, .08, .15, .25, .5, 1, 2, 5))
		return h
	}
	ratio := func(name string) metric.Float64Histogram {
		h, _ := meter.Float64Histogram(name, metric.WithUnit("1"),
			metric.WithExplicitBucketBoundaries(0, .005, .01, .025, .05, .1, .2, .5, 1))
		return h
	}
	operations := func(name string) metric.Float64Histogram {
		h, _ := meter.Float64Histogram(name, metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(.1, .25, .5, 1, 2, 3, 5, 8, 10, 15))
		return h
	}
	joined, _ := meter.Int64Counter("voice_room.media.joined")
	restarts, _ := meter.Int64Counter("voice_room.media.restart_requested")
	return &voiceQualityMetrics{
		joined:           joined,
		restartRequested: restarts,
		connectTime:      operations("voice_room.media.connect_time"),
		recoveryTime:     operations("voice_room.media.recovery_time"),
		rtt:              duration("voice_room.network.rtt"),
		jitter:           duration("voice_room.audio.jitter"),
		jitterBuffer:     duration("voice_room.audio.jitter_buffer_delay"),
		loss:             ratio("voice_room.audio.packet_loss"),
		concealment:      ratio("voice_room.audio.concealment"),
	}
}

func (m *voiceQualityMetrics) record(ctx context.Context, raw json.RawMessage) {
	var report struct {
		Path         string   `json:"path"`
		RTT          *float64 `json:"rtt"`
		Jitter       *float64 `json:"jitter"`
		JitterBuffer *float64 `json:"jitterBuffer"`
		Loss         *float64 `json:"loss"`
		Concealment  *float64 `json:"concealment"`
	}
	if len(raw) > 1024 || json.Unmarshal(raw, &report) != nil {
		return
	}
	if !slices.Contains([]string{"direct", "relay_udp", "relay_tcp", "relay_tls", "relay", "unknown"}, report.Path) {
		report.Path = "unknown"
	}
	path := metric.WithAttributes(attribute.String("network.path", report.Path))
	record := func(h metric.Float64Histogram, value *float64, max float64) {
		if value != nil && *value >= 0 && *value <= max {
			h.Record(ctx, *value, path)
		}
	}
	record(m.rtt, report.RTT, 60)
	record(m.jitter, report.Jitter, 60)
	record(m.jitterBuffer, report.JitterBuffer, 60)
	record(m.loss, report.Loss, 1)
	record(m.concealment, report.Concealment, 1)
}
