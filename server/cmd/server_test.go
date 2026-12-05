package cmd

import (
	"testing"
	"time"

	"github.com/alecthomas/kong"
)

func TestServerPollFlags(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		ok          bool
		wantIdle    time.Duration
		wantPartial time.Duration
	}{
		{"defaults", nil, true, 3 * time.Second, 0},
		{"idle 1ms", []string{"--idle-initial-delay=1ms"}, true, time.Millisecond, 0},
		{"idle 120s", []string{"--idle-initial-delay=120s"}, true, 120 * time.Second, 0},
		{"explicit idle zero", []string{"--idle-initial-delay=0s"}, false, 0, 0},
		{"idle 121s", []string{"--idle-initial-delay=121s"}, false, 0, 0},
		{"partial 10s", []string{"--partial-batch-poll-interval=10s"}, true, 3 * time.Second, 10 * time.Second},
		{"partial fractional ms", []string{"--partial-batch-poll-interval=1500us"}, false, 0, 0},
		{"partial negative", []string{"--partial-batch-poll-interval=-1s"}, false, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var root ApiCmd
			parser, err := kong.New(&root, kong.Exit(func(int) { t.Fatal("kong exited") }))
			if err != nil {
				t.Fatal(err)
			}
			_, err = parser.Parse(append([]string{"server"}, tt.args...))
			if (err == nil) != tt.ok {
				t.Fatalf("Parse(%v) = %v, want ok=%v", tt.args, err, tt.ok)
			}
			if !tt.ok {
				return
			}
			if root.Server.IdleInitialDelay != tt.wantIdle {
				t.Errorf("idle = %v, want %v", root.Server.IdleInitialDelay, tt.wantIdle)
			}
			if root.Server.PartialBatchPollInterval != tt.wantPartial {
				t.Errorf("partial = %v, want %v", root.Server.PartialBatchPollInterval, tt.wantPartial)
			}
		})
	}
}
