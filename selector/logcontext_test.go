package selector

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"go.ntppool.org/monitor/ntpdb"
)

// ctxKey marks the context a test passes in, so ctxRecorder can tell
// whether a log line was written with it.
type ctxKey struct{}

// ctxRecorder is a slog.Handler that records, for each message, whether it
// was logged with a context carrying ctxKey (the trace fields a real
// handler takes from the context).
type ctxRecorder struct {
	mu      sync.Mutex
	withCtx map[string]bool
}

func (h *ctxRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *ctxRecorder) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.withCtx == nil {
		h.withCtx = make(map[string]bool)
	}
	h.withCtx[r.Message] = ctx.Value(ctxKey{}) != nil
	return nil
}

func (h *ctxRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ctxRecorder) WithGroup(string) slog.Handler      { return h }

// The warnings for an unknown server status and for a bootstrap that
// promoted nothing are logged with the review's context.
func TestWarningsCarryContext(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxKey{}, true)

	tests := []struct {
		name string
		msg  string
		run  func(sl *Selector)
	}{
		{
			name: "unknown status",
			msg:  "skipping monitor with unknown server status",
			run: func(sl *Selector) {
				sl.skipUnknownStatuses(ctx, []ntpdb.GetMonitorPriorityRow{
					{ID: 1, Status: ntpdb.ServerScoresStatus("retired")},
				}, 1)
			},
		},
		{
			name: "bootstrap promoted nothing",
			msg:  "bootstrap: unable to promote any candidates due to constraints or the promotion budget",
			run: func(sl *Selector) {
				// the only candidate is in the server's account
				candidate := createHealthyCandidate(1, 999)
				candidate.monitor.ServerStatus = ntpdb.ServerScoresStatusCandidate
				selCtx := selectionContext{
					budget: unlimitedBudget(),
					server: &serverInfo{ID: 1, AccountID: Ptr(int64(999)), IP: "192.0.2.100", IPVersion: "4"},
				}
				limits := map[int64]*accountLimit{999: {AccountID: 999, MaxPerServer: 2}}
				sl.applyRule6BootstrapPromotion(ctx, selCtx, nil, []evaluatedMonitor{candidate}, limits, 0, 0)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &ctxRecorder{}
			sl := &Selector{log: slog.New(h)}
			tt.run(sl)
			withCtx, logged := h.withCtx[tt.msg]
			if !logged {
				t.Fatalf("%q not logged; logged: %v", tt.msg, h.withCtx)
			}
			if !withCtx {
				t.Errorf("%q logged without the context", tt.msg)
			}
		})
	}
}
