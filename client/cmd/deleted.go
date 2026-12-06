package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	"go.ntppool.org/monitor/client/config"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
)

// agentState is the part of config.AppConfig that the deletion handling
// uses. config.AppConfig satisfies it; tests fake it.
type agentState interface {
	TLSName() string
	IPv4() config.IPConfig
	IPv6() config.IPConfig
	AddressDeleted(is4 bool) bool
	MonitorDeleted() (config.MonitorDeletedMarker, bool)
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
		if _, deleted := st.MonitorDeleted(); deleted {
			if once {
				logMonitorDeleted(ctx, log, st)
				return config.ErrMonitorDeleted
			}
			if !waitForNewRegistration(ctx, log, st, deletedLogEvery) {
				return nil
			}
		}

		err := session(ctx)
		if errors.Is(err, config.ErrMonitorDeleted) && !once {
			continue
		}
		return err
	}
}

// waitForNewRegistration logs that the monitor was deleted, now and every
// interval, until the deletion marker no longer applies. It returns false
// when ctx ends first.
func waitForNewRegistration(ctx context.Context, log *slog.Logger, st agentState, every time.Duration) bool {
	registered := func() bool {
		_, deleted := st.MonitorDeleted()
		return !deleted
	}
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

// runFamily runs one IP family's work. A deleted family doesn't run: the
// loop says so once and waits until the family is live again.
func (cmd *monitorCmd) runFamily(ctx context.Context, log *slog.Logger, is4 bool, st agentState, run func(ctx context.Context, ipc config.IPConfig) error) error {
	for {
		if st.AddressDeleted(is4) {
			logAddressDeleted(ctx, log, st, is4)
			if cmd.Once {
				return config.ErrAddressDeleted
			}
		}

		ipc, _, ok := cmd.waitForProtocolActivation(ctx, is4, st, log, func() {})
		if !ok {
			return nil
		}

		err := run(ctx, ipc)
		// A batch error with the deletion signal can reach us before the
		// family watcher has cancelled run's context.
		if errors.Is(err, config.ErrAddressDeleted) || (err != nil && st.AddressDeleted(is4)) {
			continue
		}
		return err
	}
}

// watchAddressDeleted cancels ctx's cancel func with config.ErrAddressDeleted
// once the family is deleted. It returns when ctx ends.
func watchAddressDeleted(ctx context.Context, st agentState, is4 bool, cancel context.CancelCauseFunc) {
	if st.WaitFor(ctx, func() bool { return st.AddressDeleted(is4) }) {
		cancel(config.ErrAddressDeleted)
	}
}

// runUntilDeleted runs work and returns its result. If the monitor is
// deleted first, it cancels work's context and returns
// config.ErrMonitorDeleted.
func runUntilDeleted(ctx context.Context, st agentState, work func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		if st.WaitFor(ctx, func() bool { _, deleted := st.MonitorDeleted(); return deleted }) {
			cancel(config.ErrMonitorDeleted)
		}
	}()

	err := work(ctx)
	cancel(nil)
	<-watchDone
	if cause := context.Cause(ctx); errors.Is(cause, config.ErrMonitorDeleted) {
		return cause
	}
	return err
}
