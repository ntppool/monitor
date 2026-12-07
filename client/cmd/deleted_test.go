package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"connectrpc.com/connect/v2/connectproto"

	"go.ntppool.org/monitor/client/config"
	"go.ntppool.org/monitor/client/config/checkconfig"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	apiv2connect "go.ntppool.org/monitor/gen/monitor/v2/monitorv2connect"
	"go.ntppool.org/monitor/ntpdb"
)

const testTLSName = "t.devel.mon.ntppool.dev"

// fakeState is an agentState for tests. WaitFor does not block when an
// onWait hook is set: it runs the hook and checks the condition once more.
// Without a hook it waits for ctx to end.
type fakeState struct {
	mu      sync.Mutex
	tlsName string
	v4, v6  config.IPConfig
	marker  *config.MonitorDeletedMarker
	marks   []string
	reloads int
	waits   int

	onReload func(f *fakeState) error
	onWait   func(f *fakeState, n int)
}

func newFakeState() *fakeState {
	v4 := netip.MustParseAddr("192.0.2.10")
	v6 := netip.MustParseAddr("2001:db8::10")
	return &fakeState{
		tlsName: testTLSName,
		v4:      config.IPConfig{IP: &v4, Status: ntpdb.MonitorsStatusActive},
		v6:      config.IPConfig{IP: &v6, Status: ntpdb.MonitorsStatusActive},
	}
}

func (f *fakeState) TLSName() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tlsName
}

func (f *fakeState) IPv4() config.IPConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v4
}

func (f *fakeState) IPv6() config.IPConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v6
}

func (f *fakeState) MonitorDeleted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.marker != nil
}

func (f *fakeState) MarkMonitorDeleted(_ context.Context, tlsName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marks = append(f.marks, tlsName)
	f.marker = &config.MonitorDeletedMarker{TLSName: tlsName}
	return nil
}

func (f *fakeState) Reload(context.Context) error {
	f.mu.Lock()
	f.reloads++
	hook := f.onReload
	f.mu.Unlock()
	if hook != nil {
		return hook(f)
	}
	return nil
}

func (f *fakeState) WaitFor(ctx context.Context, cond func() bool) bool {
	if cond() {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	f.mu.Lock()
	f.waits++
	n := f.waits
	hook := f.onWait
	f.mu.Unlock()
	if hook == nil {
		<-ctx.Done()
		return cond()
	}
	hook(f, n)
	return cond()
}

func (f *fakeState) setStatus(is4 bool, s ntpdb.MonitorsStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if is4 {
		f.v4.Status = s
	} else {
		f.v6.Status = s
	}
}

func (f *fakeState) setIP(is4 bool, addr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ip := netip.MustParseAddr(addr)
	if is4 {
		f.v4.IP = &ip
	} else {
		f.v6.IP = &ip
	}
}

func (f *fakeState) clearIP(is4 bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if is4 {
		f.v4 = config.IPConfig{}
	} else {
		f.v6 = config.IPConfig{}
	}
}

func (f *fakeState) setMarker(set bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if set {
		f.marker = &config.MonitorDeletedMarker{TLSName: f.tlsName}
	} else {
		f.marker = nil
	}
}

func (f *fakeState) waitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waits
}

func (f *fakeState) counts() (marks []string, reloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.marks...), f.reloads
}

func testLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func deletedErr(t *testing.T, tlsName string, remains bool) error {
	t.Helper()
	detail, err := connectproto.NewErrorDetail(&apiv2.MonitorDeleted{
		TlsName:        tlsName,
		IpBytes:        netip.MustParseAddr("2001:db8::10").AsSlice(),
		MonitorRemains: remains,
	})
	if err != nil {
		t.Fatal(err)
	}
	return connect.NewError(connect.CodeNotFound, "monitor address deleted").WithDetail(detail)
}

func TestMonitorDeletedDetail(t *testing.T) {
	detailErr := deletedErr(t, testTLSName, true)
	detail, err := connectproto.NewErrorDetail(&apiv2.MonitorDeleted{TlsName: testTLSName})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("x"), false},
		{"not found without detail", connect.NewError(connect.CodeNotFound, "no such monitor"), false},
		{"not found with detail", detailErr, true},
		{"wrapped", fmt.Errorf("getting server list: %w", detailErr), true},
		{"unauthenticated with detail", connect.NewError(connect.CodeUnauthenticated, "x").WithDetail(detail), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := monitorDeletedDetail(tt.err)
			if ok != tt.want {
				t.Fatalf("ok = %v, want %v", ok, tt.want)
			}
			if ok && got.GetTlsName() != testTLSName {
				t.Errorf("tls name = %q", got.GetTlsName())
			}
		})
	}
}

func TestHandleDeletedSignal(t *testing.T) {
	tests := []struct {
		name      string
		err       func(t *testing.T) error
		tlsName   string
		reload    func(f *fakeState) error
		want      bool
		wantMarks []string
		reloads   int
	}{
		{name: "plain not_found", err: func(*testing.T) error { return connect.NewError(connect.CodeNotFound, "no such monitor") }},
		{name: "unauthenticated", err: func(*testing.T) error { return connect.NewError(connect.CodeUnauthenticated, "x") }},
		{name: "other TLS name", err: func(t *testing.T) error { return deletedErr(t, "old.devel.mon.ntppool.dev", false) }},
		{name: "empty TLS name in detail", err: func(t *testing.T) error { return deletedErr(t, "", false) }},
		{name: "agent TLSName empty", tlsName: "-", err: func(t *testing.T) error { return deletedErr(t, "", false) }},
		{
			name: "monitor deleted", err: func(t *testing.T) error { return deletedErr(t, testTLSName, false) },
			want: true, wantMarks: []string{testTLSName},
		},
		{
			name: "address deleted", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			reload: func(f *fakeState) error { f.setStatus(false, ntpdb.MonitorsStatusDeleted); return nil },
			want:   true, reloads: 1,
		},
		{
			// setup replaced the address under the same name; the family
			// restarts with the new address
			name: "address replaced", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			reload: func(f *fakeState) error { f.setIP(false, "2001:db8::11"); return nil },
			want:   true, reloads: 1,
		},
		{
			// a new address that isn't live yet is still a new address
			name: "address replaced, new one paused", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			reload: func(f *fakeState) error {
				f.setIP(false, "2001:db8::11")
				f.setStatus(false, ntpdb.MonitorsStatusPaused)
				return nil
			},
			want: true, reloads: 1,
		},
		{
			name: "address removed", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			reload: func(f *fakeState) error {
				f.clearIP(false)
				return nil
			},
			want: true, reloads: 1,
		},
		{
			name: "servers disagree", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			reload:  func(*fakeState) error { return nil },
			reloads: 1,
		},
		{
			name: "reload fails", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			reload: func(f *fakeState) error {
				f.setStatus(false, ntpdb.MonitorsStatusDeleted)
				return errors.New("reload failed")
			},
			reloads: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeState()
			switch tt.tlsName {
			case "":
			case "-":
				st.tlsName = ""
			default:
				st.tlsName = tt.tlsName
			}
			st.onReload = tt.reload
			log, _ := testLogger()

			got := handleDeletedSignal(t.Context(), log, false, tt.err(t), st)
			if got != tt.want {
				t.Errorf("handled = %v, want %v", got, tt.want)
			}
			marks, reloads := st.counts()
			if fmt.Sprint(marks) != fmt.Sprint(tt.wantMarks) {
				t.Errorf("marks = %v, want %v", marks, tt.wantMarks)
			}
			if reloads != tt.reloads {
				t.Errorf("reloads = %d, want %d", reloads, tt.reloads)
			}
		})
	}
}

func TestDoMonitorBatchKeepsConnectError(t *testing.T) {
	srv := connect.NewServer()
	apiv2connect.RegisterMonitorServiceHandler(srv, &serversHandler{err: deletedErr(t, testTLSName, true)})
	client := apiv2connect.NewMonitorServiceClient(connect.NewClient(connectinprocess.New(srv)))

	ip := netip.MustParseAddr("2001:db8::10")
	cmd := &monitorCmd{}
	_, err := cmd.doMonitorBatch(t.Context(), config.IPConfig{IP: &ip}, client, checkconfig.NewConfigger(nil), nil)
	if err == nil {
		t.Fatal("want an error")
	}
	if _, ok := monitorDeletedDetail(err); !ok {
		t.Errorf("detail lost from %v", err)
	}
}

const (
	monitorCopy = "was deleted on the server; monitoring stopped; run 'ntppool-agent setup' to register again"
	addressCopy = "was deleted from monitor " + testTLSName + "; IPv6 monitoring stopped; run 'ntppool-agent setup' to register it again"
)

func TestRunSessions(t *testing.T) {
	tests := []struct {
		name         string
		marker       bool
		once         bool
		session      func(f *fakeState, call int) error
		onWait       func(f *fakeState, n int)
		wantErr      string
		wantSessions int
		wantCopies   int
	}{
		{
			name: "deleted at start, once", marker: true, once: true,
			wantErr: config.ErrMonitorDeleted.Error(), wantSessions: 0, wantCopies: 1,
		},
		{
			name: "deleted at start, new key on 3rd wait", marker: true,
			session: func(*fakeState, int) error { return nil },
			onWait: func(f *fakeState, n int) {
				if n == 3 {
					f.setMarker(false)
				}
			},
			wantSessions: 1, wantCopies: 3,
		},
		{
			name: "deleted mid-session",
			session: func(f *fakeState, call int) error {
				if call == 1 {
					f.setMarker(true)
					return fmt.Errorf("waiting for config: %w", config.ErrMonitorDeleted)
				}
				return nil
			},
			onWait: func(f *fakeState, n int) {
				if n == 1 {
					f.setMarker(false)
				}
			},
			wantSessions: 2, wantCopies: 1,
		},
		{
			name: "deleted mid-session, once", once: true,
			session:      func(*fakeState, int) error { return config.ErrMonitorDeleted },
			wantErr:      config.ErrMonitorDeleted.Error(),
			wantSessions: 1, wantCopies: 1,
		},
		{
			name:         "other error",
			session:      func(*fakeState, int) error { return errors.New("x") },
			wantErr:      "x",
			wantSessions: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			st := newFakeState()
			st.setMarker(tt.marker)
			st.onWait = tt.onWait
			log, buf := testLogger()

			sessions := 0
			err := runSessions(ctx, log, st, tt.once, func(context.Context) error {
				sessions++
				if tt.session == nil {
					return nil
				}
				return tt.session(st, sessions)
			})

			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("err = %v, want nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if sessions != tt.wantSessions {
				t.Errorf("sessions = %d, want %d", sessions, tt.wantSessions)
			}
			if n := strings.Count(buf.String(), monitorCopy); n != tt.wantCopies {
				t.Errorf("monitor copy logged %d times, want %d\n%s", n, tt.wantCopies, buf)
			}
			if !strings.Contains(buf.String(), "monitor "+testTLSName+" ") && tt.wantCopies > 0 {
				t.Errorf("copy lacks the monitor name\n%s", buf)
			}
		})
	}
}

func TestRunSessionsStopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	st := newFakeState()
	st.setMarker(true)
	log, _ := testLogger()

	done := make(chan error, 1)
	go func() {
		done <- runSessions(ctx, log, st, false, func(context.Context) error {
			t.Error("session started while the monitor is deleted")
			return nil
		})
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runSessions did not return after ctx ended")
	}
}

func TestRunFamily(t *testing.T) {
	tests := []struct {
		name       string
		status     ntpdb.MonitorsStatus
		marker     bool
		once       bool
		sanityOnly bool
		run        func(ctx context.Context, cancel context.CancelFunc, f *fakeState, call int) error
		onWait     func(f *fakeState, n int)
		wantErr    error
		wantRuns   int
		wantCopies int
		wantLog    string
	}{
		{
			name: "deleted at start, once", status: ntpdb.MonitorsStatusDeleted, once: true,
			wantErr: config.ErrAddressDeleted, wantCopies: 1,
		},
		{
			name: "re-registered", status: ntpdb.MonitorsStatusDeleted,
			onWait: func(f *fakeState, n int) {
				f.setStatus(false, ntpdb.MonitorsStatusTesting)
			},
			wantRuns: 1, wantCopies: 1,
		},
		{
			// The 1st wait is the watcher during the 1st run: the address
			// is deleted. The 2nd is the activation wait: it is live
			// again. The watcher of the 2nd run finds nothing.
			name: "deleted while running", status: ntpdb.MonitorsStatusActive,
			run: func(ctx context.Context, cancel context.CancelFunc, f *fakeState, call int) error {
				if call == 1 {
					<-ctx.Done()
					return nil
				}
				cancel()
				return nil
			},
			onWait: func(f *fakeState, n int) {
				switch n {
				case 1:
					f.setStatus(false, ntpdb.MonitorsStatusDeleted)
				case 2:
					f.setStatus(false, ntpdb.MonitorsStatusActive)
				}
			},
			wantRuns: 2, wantCopies: 1,
		},
		{
			// the batch error's Reload recorded the deletion, but the
			// watcher hasn't seen it; runUntil checks the address itself
			name: "deleted while running, raw error, once", status: ntpdb.MonitorsStatusActive, once: true,
			run: func(ctx context.Context, cancel context.CancelFunc, f *fakeState, call int) error {
				f.setStatus(false, ntpdb.MonitorsStatusDeleted)
				return errors.New("getting server list: not_found: monitor address deleted")
			},
			wantErr: config.ErrAddressDeleted, wantRuns: 1, wantCopies: 1,
		},
		{
			// no config manager runs, so waiting for activation never ends
			name: "deleted at start, sanity-only", status: ntpdb.MonitorsStatusDeleted, sanityOnly: true,
			wantErr: config.ErrAddressDeleted, wantCopies: 1,
		},
		{
			// all addresses deleted: runSessions reports the monitor,
			// not each address
			name: "monitor deleted", status: ntpdb.MonitorsStatusDeleted, marker: true,
		},
		{
			name: "monitor deleted, once", status: ntpdb.MonitorsStatusDeleted, marker: true, once: true,
		},
		{
			name: "paused, once", status: ntpdb.MonitorsStatusPaused, once: true,
			wantLog: "IPv6 status is paused; not waiting for activation",
		},
		{
			name: "paused", status: ntpdb.MonitorsStatusPaused,
			onWait: func(f *fakeState, n int) {
				f.setStatus(false, ntpdb.MonitorsStatusActive)
			},
			wantRuns: 1, wantLog: "IPv6 status is paused, waiting for activation",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			st := newFakeState()
			st.setStatus(false, tt.status)
			st.setMarker(tt.marker)
			st.onWait = tt.onWait
			log, buf := testLogger()

			runs := 0
			cmd := &monitorCmd{Once: tt.once, SanityOnly: tt.sanityOnly}
			err := cmd.runFamily(ctx, log, false, st, func(ctx context.Context, ipc config.IPConfig) error {
				runs++
				if tt.run == nil {
					return nil
				}
				return tt.run(ctx, cancel, st, runs)
			})

			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if runs != tt.wantRuns {
				t.Errorf("run calls = %d, want %d", runs, tt.wantRuns)
			}
			if n := strings.Count(buf.String(), addressCopy); n != tt.wantCopies {
				t.Errorf("address copy logged %d times, want %d\n%s", n, tt.wantCopies, buf)
			}
			if tt.wantCopies > 0 && !strings.Contains(buf.String(), "IPv6 address 2001:db8::10 ") {
				t.Errorf("copy lacks the address\n%s", buf)
			}
			if tt.wantLog != "" && !strings.Contains(buf.String(), tt.wantLog) {
				t.Errorf("log lacks %q\n%s", tt.wantLog, buf)
			}
			if tt.wantLog == "" && strings.Contains(buf.String(), "waiting for activation") && tt.status == ntpdb.MonitorsStatusDeleted {
				t.Errorf("deleted family logged an activation wait\n%s", buf)
			}
		})
	}
}

func TestRunUntil(t *testing.T) {
	errWork := errors.New("work failed")
	tests := []struct {
		name   string
		onWait func(f *fakeState, n int)
		// work gets the fake and a func that cancels the parent context
		work      func(ctx context.Context, f *fakeState, cancelParent context.CancelFunc) error
		wantErr   error
		wantCause error // the cause of work's context when work returned
	}{
		{
			// --once and --sanity-only: the work ends on its own
			name:    "work ends",
			work:    func(context.Context, *fakeState, context.CancelFunc) error { return nil },
			wantErr: nil,
		},
		{
			name:    "work fails",
			work:    func(context.Context, *fakeState, context.CancelFunc) error { return errWork },
			wantErr: errWork,
		},
		{
			name: "cond holds while work blocks",
			onWait: func(f *fakeState, n int) {
				_ = f.MarkMonitorDeleted(context.Background(), testTLSName)
			},
			work: func(ctx context.Context, _ *fakeState, _ context.CancelFunc) error {
				<-ctx.Done()
				return ctx.Err()
			},
			wantErr:   config.ErrMonitorDeleted,
			wantCause: config.ErrMonitorDeleted,
		},
		{
			// the watcher waits, without a hook, until runUntil stops it
			name: "cond holds when work returns",
			work: func(ctx context.Context, f *fakeState, _ context.CancelFunc) error {
				for f.waitCount() == 0 {
					time.Sleep(time.Millisecond)
				}
				_ = f.MarkMonitorDeleted(ctx, testTLSName)
				return errWork
			},
			wantErr: config.ErrMonitorDeleted,
		},
		{
			name: "parent ctx cancelled",
			work: func(ctx context.Context, _ *fakeState, cancelParent context.CancelFunc) error {
				cancelParent()
				<-ctx.Done()
				return errWork
			},
			wantErr:   errWork,
			wantCause: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			st := newFakeState()
			st.onWait = tt.onWait

			var workCause error
			done := make(chan error, 1)
			go func() {
				done <- runUntil(ctx, st, st.MonitorDeleted, config.ErrMonitorDeleted, func(ctx context.Context) error {
					err := tt.work(ctx, st, cancel)
					workCause = context.Cause(ctx)
					return err
				})
			}()

			select {
			case err := <-done:
				if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
					t.Errorf("err = %v, want %v", err, tt.wantErr)
				}
				if !errors.Is(workCause, tt.wantCause) || (tt.wantCause == nil && workCause != nil) {
					t.Errorf("work's context cause = %v, want %v", workCause, tt.wantCause)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("runUntil did not return")
			}
		})
	}
}

func TestRunFamilyAddressReplaced(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	st := newFakeState()
	// the family watcher's first wait sees the new address
	st.onWait = func(f *fakeState, n int) {
		if n == 1 {
			f.setIP(false, "2001:db8::11")
		}
	}
	log, _ := testLogger()

	var ips []string
	cmd := &monitorCmd{}
	err := cmd.runFamily(ctx, log, false, st, func(ctx context.Context, ipc config.IPConfig) error {
		ips = append(ips, ipc.IP.String())
		if len(ips) == 1 {
			<-ctx.Done()
			return nil
		}
		cancel()
		return nil
	})
	if err != nil {
		t.Errorf("err = %v, want nil", err)
	}
	if fmt.Sprint(ips) != "[2001:db8::10 2001:db8::11]" {
		t.Errorf("runs with %v, want the old and then the new address", ips)
	}
}

// A family without an address at start waits for one, as a family that
// loses its address does, and runs once it is live. With --once it
// doesn't wait.
func TestFamilyWorkWithoutAddress(t *testing.T) {
	tests := []struct {
		name    string
		once    bool
		wantIPs string
		wantLog string
	}{
		{name: "waits", wantIPs: "[2001:db8::11]", wantLog: "IPv6 status is none, waiting for activation"},
		{name: "once", once: true, wantIPs: "[]", wantLog: "IPv6 status is none; not waiting for activation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			st := newFakeState()
			st.clearIP(false)
			st.onWait = func(f *fakeState, n int) {
				f.setIP(false, "2001:db8::11")
				f.setStatus(false, ntpdb.MonitorsStatusActive)
			}
			log, buf := testLogger()

			ips := []string{}
			cmd := &monitorCmd{Once: tt.once}
			work := cmd.familyWork(log, false, st, func(ctx context.Context, ipc config.IPConfig) error {
				ips = append(ips, ipc.IP.String())
				cancel()
				return nil
			})
			if err := work(ctx); err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			if fmt.Sprint(ips) != tt.wantIPs {
				t.Errorf("runs with %v, want %s\n%s", ips, tt.wantIPs, buf)
			}
			if !strings.Contains(buf.String(), tt.wantLog) {
				t.Errorf("log lacks %q\n%s", tt.wantLog, buf)
			}
		})
	}
}

func TestRunFamilies(t *testing.T) {
	errX := errors.New("x")
	tests := []struct {
		name        string
		first       error
		want        error
		wantStopped bool
	}{
		// --once: a deleted family doesn't stop the live one
		{name: "address deleted", first: config.ErrAddressDeleted, want: config.ErrAddressDeleted},
		{name: "other error", first: errX, want: errX, wantStopped: true},
		{name: "no error", first: nil, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stopped bool
			err := runFamilies(t.Context(),
				func(ctx context.Context) error { return tt.first },
				func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						stopped = true
					case <-time.After(100 * time.Millisecond):
					}
					return nil
				},
			)
			if !errors.Is(err, tt.want) || (tt.want == nil && err != nil) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if stopped != tt.wantStopped {
				t.Errorf("live family stopped = %v, want %v", stopped, tt.wantStopped)
			}
		})
	}
}

// sessionConfig is a config.AppConfig for runSession tests. Methods it
// doesn't define panic through the nil embedded interface.
type sessionConfig struct {
	config.AppConfig
	*fakeState
	waiting chan struct{} // closed when WaitUntilLive waits
}

func (c *sessionConfig) TLSName() string { return c.fakeState.TLSName() }

func (c *sessionConfig) IPv4() config.IPConfig { return c.fakeState.IPv4() }

func (c *sessionConfig) IPv6() config.IPConfig { return c.fakeState.IPv6() }

func (c *sessionConfig) MonitorDeleted() bool { return c.fakeState.MonitorDeleted() }

func (c *sessionConfig) Reload(ctx context.Context) error { return c.fakeState.Reload(ctx) }

func (c *sessionConfig) WaitFor(ctx context.Context, cond func() bool) bool {
	return c.fakeState.WaitFor(ctx, cond)
}

func (c *sessionConfig) MarkMonitorDeleted(ctx context.Context, tlsName string) error {
	return c.fakeState.MarkMonitorDeleted(ctx, tlsName)
}

// WaitUntilLive waits for an activation that doesn't come, as the real
// one does for a deleted monitor: only ctx ends it.
func (c *sessionConfig) WaitUntilLive(ctx context.Context) error {
	close(c.waiting)
	<-ctx.Done()
	return nil
}

// A deletion while the session waits in WaitUntilLive ends the session.
func TestRunSessionDeletedWhileWaiting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := &sessionConfig{fakeState: newFakeState(), waiting: make(chan struct{})}
	cfg.onWait = func(f *fakeState, n int) {
		<-cfg.waiting
		_ = f.MarkMonitorDeleted(ctx, testTLSName)
	}
	log, buf := testLogger()

	cmd := &monitorCmd{}
	cli := &ClientCmd{Config: cfg}
	done := make(chan error, 1)
	go func() {
		done <- cmd.runSession(ctx, log, cli, &sessionTracing{cli: cli, log: log})
	}()

	select {
	case err := <-done:
		if !errors.Is(err, config.ErrMonitorDeleted) {
			t.Errorf("err = %v, want %v\n%s", err, config.ErrMonitorDeleted, buf)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("session still waiting after the monitor was deleted\n%s", buf)
	}
}

// seqState returns the IPv6 configs in seq, one per IPv6 call, and the
// last one after that.
type seqState struct {
	*fakeState
	seq []config.IPConfig
	n   int
}

func (s *seqState) IPv6() config.IPConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.seq[min(s.n, len(s.seq)-1)]
	s.n++
	return c
}

func (s *seqState) WaitFor(ctx context.Context, cond func() bool) bool {
	if cond() {
		return true
	}
	s.mu.Lock()
	s.waits++
	s.mu.Unlock()
	return cond()
}

// waitForProtocolActivation returns the config that was live, not one read
// again afterwards, which can have lost its address by then.
func TestWaitForProtocolActivationReturnsLiveConfig(t *testing.T) {
	ip := netip.MustParseAddr("2001:db8::11")
	live := config.IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &ip}
	tests := []struct {
		name string
		seq  []config.IPConfig
	}{
		// the first check, the wait's first check, and its check after a
		// change, which is live; then the address is gone
		{"address gone after activation", []config.IPConfig{{}, {}, live, {}}},
		{"live at once", []config.IPConfig{live, {}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &seqState{fakeState: newFakeState(), seq: tt.seq}
			log, _ := testLogger()
			cmd := &monitorCmd{}
			ipc, _, ok := cmd.waitForProtocolActivation(t.Context(), false, st, log, func() {})
			if !ok {
				t.Fatal("ok = false")
			}
			if !ipc.IsLive() {
				t.Errorf("returned %+v, want the live config", ipc)
			}
		})
	}
}
