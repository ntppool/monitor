package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	"go.ntppool.org/common/logger"

	"go.ntppool.org/monitor/client/config"
	"go.ntppool.org/monitor/client/metrics"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
)

// agentState is the part of config.AppConfig that the deletion handling
// uses. config.AppConfig satisfies it; tests fake it.
type agentState interface {
	TLSName() string
	IPv4() config.IPConfig
	IPv6() config.IPConfig
	MonitorDeleted() bool
	MarkMonitorDeleted(ctx context.Context, tlsName string) error
	Reload(ctx context.Context) error
	WaitFor(ctx context.Context, cond func() bool) bool
}

var _ agentState = config.AppConfig(nil)

func familyName(is4 bool) string {
	if is4 {
		return "IPv4"
	}
	return "IPv6"
}

func familyConfig(st agentState, is4 bool) config.IPConfig {
	if is4 {
		return st.IPv4()
	}
	return st.IPv6()
}

// monitorDeletedDetail returns the MonitorDeleted detail of a not_found
// connect error anywhere in err's chain.
func monitorDeletedDetail(err error) (*apiv2.MonitorDeleted, bool) {
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || cerr.Code() != connect.CodeNotFound {
		return nil, false
	}
	for _, d := range cerr.Details() {
		msg, err := connectproto.UnmarshalErrorDetail(d)
		if err != nil {
			continue
		}
		if md, ok := msg.(*apiv2.MonitorDeleted); ok {
			return md, true
		}
	}
	return nil, false
}

// detailForName reports whether detail is for tlsName, the agent's current
// name. A detail for another name is stale; an empty name never matches.
func detailForName(detail *apiv2.MonitorDeleted, tlsName string) bool {
	return tlsName != "" && detail.GetTlsName() == tlsName
}

// handleDeletedSignal records a deletion reported by monitor-api in err. It
// reports whether the family (or the whole monitor) is deleted afterwards.
func handleDeletedSignal(ctx context.Context, log *slog.Logger, is4 bool, err error, st agentState) bool {
	detail, ok := monitorDeletedDetail(err)
	if !ok {
		return false
	}

	tlsName := st.TLSName()
	if !detailForName(detail, tlsName) {
		log.DebugContext(ctx, "ignoring MonitorDeleted detail for another monitor name",
			"detail_tls_name", detail.GetTlsName(), "tls_name", tlsName)
		return false
	}

	if !detail.GetMonitorRemains() {
		if err := st.MarkMonitorDeleted(ctx, tlsName); err != nil {
			log.ErrorContext(ctx, "could not save the deleted monitor state", "err", err)
		}
		return true
	}

	if err := st.Reload(ctx); err != nil {
		log.ErrorContext(ctx, "reloading config after MonitorDeleted failed", "err", err)
		return false
	}
	ipc := familyConfig(st, is4)
	if !ipc.IsDeleted() {
		// The family's address was replaced or removed: runFamily
		// restarts the family, which waits until it is live again.
		if old, ok := netip.AddrFromSlice(detail.GetIpBytes()); ok {
			switch {
			case ipc.IP == nil:
				log.InfoContext(ctx, familyName(is4)+" address removed", "old_ip", old.Unmap())
				return true
			case *ipc.IP != old.Unmap():
				log.InfoContext(ctx, familyName(is4)+" address changed",
					"old_ip", old.Unmap(), "ip", ipc.IP)
				return true
			}
		}
		log.ErrorContext(ctx, "monitor-api reports the "+familyName(is4)+" address deleted, but the api lists it as active",
			"deleted_on", detail.GetDeletedOn().AsTime(), "ip", ipc.IP)
		return false
	}
	return true
}

// deletedLogEvery is how often the agent repeats the monitor deleted
// message while it waits for a new registration.
const deletedLogEvery = time.Hour

func logMonitorDeleted(ctx context.Context, log *slog.Logger, st agentState) {
	log.WarnContext(ctx, fmt.Sprintf("monitor %s was deleted on the server; monitoring stopped; run 'ntppool-agent setup' to register again", st.TLSName()),
		"tls_name", st.TLSName())
}

func logAddressDeleted(ctx context.Context, log *slog.Logger, st agentState, is4 bool) {
	ipc := familyConfig(st, is4)
	fam := familyName(is4)
	log.WarnContext(ctx, fmt.Sprintf("%s address %s was deleted from monitor %s; %s monitoring stopped; run 'ntppool-agent setup' to register it again",
		fam, ipc.IP, st.TLSName(), fam),
		"ip", ipc.IP, "tls_name", st.TLSName())
}

// runSessions runs session until it ends for another reason than a deleted
// monitor. While the monitor is deleted it waits for a new registration
// instead, unless once is set; then it returns config.ErrMonitorDeleted.
func runSessions(ctx context.Context, log *slog.Logger, st agentState, once bool, session func(ctx context.Context) error) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		if st.MonitorDeleted() {
			if once {
				logMonitorDeleted(ctx, log, st)
				return config.ErrMonitorDeleted
			}
			if !waitForNewRegistration(ctx, log, st, deletedLogEvery) {
				return nil
			}
		}

		err := session(ctx)
		if errors.Is(err, config.ErrMonitorDeleted) {
			if once {
				logMonitorDeleted(ctx, log, st)
				return err
			}
			continue
		}
		return err
	}
}

// waitForNewRegistration logs that the monitor was deleted, now and every
// interval, until the deletion marker no longer applies. It returns false
// when ctx ends first.
func waitForNewRegistration(ctx context.Context, log *slog.Logger, st agentState, every time.Duration) bool {
	registered := func() bool { return !st.MonitorDeleted() }
	for {
		if registered() {
			return true
		}
		logMonitorDeleted(ctx, log, st)

		waitCtx, cancel := context.WithTimeout(ctx, every)
		ok := st.WaitFor(waitCtx, registered)
		cancel()
		if ok {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
	}
}

// familyWork returns the work for one IP family: runFamily with a logger
// for the family.
func (cmd *monitorCmd) familyWork(log *slog.Logger, is4 bool, st agentState, run func(ctx context.Context, ipc config.IPConfig) error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		ipLog := log.With("ip_version", metrics.IPVersion(is4))
		ctx = logger.NewContext(ctx, ipLog)
		// a family without an address waits for one in runFamily
		return cmd.runFamily(ctx, ipLog, is4, st, run)
	}
}

// runFamily runs one IP family's work. A deleted family doesn't run: the
// loop says so once and waits until the family is live again.
func (cmd *monitorCmd) runFamily(ctx context.Context, log *slog.Logger, is4 bool, st agentState, run func(ctx context.Context, ipc config.IPConfig) error) error {
	// --once and --sanity-only run no config manager, so waiting for
	// activation would never end
	once := cmd.Once || cmd.SanityOnly
	for {
		if st.MonitorDeleted() {
			// the deletion ends the session, and runSessions reports
			// the monitor once instead of each address
			return nil
		}
		cur := familyConfig(st, is4)
		switch {
		case cur.IsDeleted():
			logAddressDeleted(ctx, log, st, is4)
			if once {
				return config.ErrAddressDeleted
			}
		case once && !cur.IsLive():
			log.InfoContext(ctx, familyName(is4)+" status is "+statusName(cur)+"; not waiting for activation")
			return nil
		}

		ipc, _, ok := cmd.waitForProtocolActivation(ctx, is4, st, log, func() {})
		if !ok {
			return nil
		}

		// Restart the family when its address is deleted or replaced.
		changed := func() bool {
			cur := familyConfig(st, is4)
			return cur.IsDeleted() || cur.IP == nil || *cur.IP != *ipc.IP
		}
		err := runUntil(ctx, st, changed, errFamilyChanged, func(ctx context.Context) error {
			return run(ctx, ipc)
		})
		if errors.Is(err, errFamilyChanged) {
			continue
		}
		return err
	}
}

// errFamilyChanged ends a family run whose address was deleted or replaced.
var errFamilyChanged = errors.New("IP family address changed")

// statusName is the family's status for log messages.
func statusName(ipc config.IPConfig) string {
	if ipc.Status == "" {
		return "none"
	}
	return string(ipc.Status)
}

// runUntil runs work until it returns. When cond holds first, it cancels
// work's context with cause. It returns cause when cond holds once work has
// returned, or when work's context ended with cause; otherwise work's
// result. The check after work returns catches a deletion recorded by work
// itself, such as a batch error's Reload, before the watcher saw it.
func runUntil(ctx context.Context, st agentState, cond func() bool, cause error, work func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		if st.WaitFor(ctx, cond) {
			cancel(cause)
		}
	}()

	err := work(ctx)
	cancel(nil)
	<-watchDone
	if cond() || errors.Is(context.Cause(ctx), cause) {
		return cause
	}
	return err
}

// runFamilies runs the family loops and MQTT in an errgroup. A family that
// returns config.ErrAddressDeleted (--once) doesn't stop the others; the
// error is returned after they finish.
func runFamilies(ctx context.Context, works ...func(ctx context.Context) error) error {
	g, ctx := errgroup.WithContext(ctx)
	var deleted atomic.Bool
	for _, w := range works {
		g.Go(func() error {
			err := w(ctx)
			if errors.Is(err, config.ErrAddressDeleted) {
				deleted.Store(true)
				return nil
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if deleted.Load() {
		return config.ErrAddressDeleted
	}
	return nil
}
