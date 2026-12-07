package cmd

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"go.ntppool.org/monitor/server"
)

// fakeMQTT is an MQTT connection that ends only when disconnected.
type fakeMQTT struct {
	done chan struct{}
	once sync.Once
}

func (f *fakeMQTT) Done() <-chan struct{} { return f.done }

func (f *fakeMQTT) Disconnect(context.Context) error {
	f.once.Do(func() { close(f.done) })
	return nil
}

func TestServicesRunStopsOnAPIError(t *testing.T) {
	tests := []struct {
		name    string
		scfg    server.Config
		wantErr string
	}{
		{
			name:    "invalid poll setting",
			scfg:    server.Config{IdleInitialDelay: -time.Second},
			wantErr: "srv setup",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mq := &fakeMQTT{done: make(chan struct{})}
			s := services{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				mq:  mq,
				runMQ: func(ctx context.Context) error {
					<-ctx.Done()
					return nil
				},
				scfg:       tt.scfg,
				reg:        prometheus.NewRegistry(),
				healthPort: 0,
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- s.run(ctx) }()

			select {
			case err := <-errc:
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("run() = %v, want error containing %q", err, tt.wantErr)
				}
			case <-time.After(5 * time.Second):
				cancel()
				t.Fatal("run() did not return after NewServer failed")
			}
			select {
			case <-mq.done:
			default:
				t.Error("MQTT was not disconnected")
			}
		})
	}
}
