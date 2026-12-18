// Package beautyotel 把 OpenTelemetry 组件接入 Beauty 的应用生命周期。
package beautyotel

import (
	"github.com/rushteam/beauty"
	"github.com/rushteam/beauty/pkg/service/telemetry"
)

// WithTrace 接入链路追踪。通过 telemetry.WithTraceExporter 注入所选导出器。
func WithTrace(opts ...telemetry.TraceOption) beauty.Option {
	return beauty.WithComponent(telemetry.NewTraceComponent(opts...))
}

// WithMetric 接入指标采集。通过 telemetry.WithMetricReader 注入所选读取器。
func WithMetric(opts ...telemetry.MetricOption) beauty.Option {
	return beauty.WithComponent(telemetry.NewMetricComponent(opts...))
}
