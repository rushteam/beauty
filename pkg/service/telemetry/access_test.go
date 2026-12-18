package telemetry

import (
	"context"
	"sync"
	"testing"
)

func TestConcurrentTelemetryAccess(t *testing.T) {
	tests := []struct {
		name string
		use  func()
	}{
		{"meter", func() { _ = Meter() }},
		{"tracer", func() {
			_, span := SpanFromContext(context.Background(), "test")
			span.End()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					<-start
					tt.use()
				})
			}
			close(start)
			wg.Wait()
		})
	}
}
