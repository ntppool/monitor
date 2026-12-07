package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	otrace "go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.ntppool.org/pingtrace/traceroute"

	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/tracing"
	"go.ntppool.org/common/version"

	"go.ntppool.org/monitor/api"
	"go.ntppool.org/monitor/client/config"
	"go.ntppool.org/monitor/client/config/checkconfig"
	"go.ntppool.org/monitor/client/localok"
	"go.ntppool.org/monitor/client/metrics"
	"go.ntppool.org/monitor/client/monitor"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	apiv2connect "go.ntppool.org/monitor/gen/monitor/v2/monitorv2connect"

	"go.ntppool.org/monitor/mqttcm"
)

// Todo:
//   - Check status.Leap != ntp.LeapNotInSync

const (
	DefaultConfigWait     = 3 * time.Second // MQTT startup config poll
	DefaultMQTTWait       = 2 * time.Second
	DefaultFetchInterval  = 60 * time.Minute
	DefaultErrorRetryBase = 10 * time.Second
)

type monitorCmd struct {
	Once       bool `name:"once" help:"Only run once instead of forever"`
	SanityOnly bool `name:"sanity-only" help:"Only run the local sanity check"`
}

func (cmd *monitorCmd) Run(ctx context.Context, cli *ClientCmd) error {
	ctx, stopMonitor := context.WithCancel(ctx)
	defer stopMonitor()

	log := logger.FromContext(ctx).With("env", cli.DeployEnv.String())
	ctx = logger.NewContext(ctx, log)

	log.WarnContext(ctx, "starting ntppool-agent", "version", version.Version())

	g, ctx := errgroup.WithContext(ctx)

	// Start the config manager early so it can watch for file changes
	// during WaitUntilLive. It outlives the sessions, so it keeps watching
	// state.json after the monitor was deleted.

	if !cmd.SanityOnly && !cmd.Once {
		g.Go(func() error {
			log.InfoContext(ctx, "starting AppConfig manager early for file watching", "name", cli.Config.TLSName())
			return cli.Config.Manager(ctx)
		})
	}

	// Tracing is set up once per process, by the first session that has its
	// certificates, and shut down when Run returns.
	tr := &sessionTracing{cli: cli, log: log}
	defer tr.shutdown()

	// --sanity-only runs no config manager, so it can't see a new
	// registration either; it ends like --once.
	once := cmd.Once || cmd.SanityOnly
	err := runSessions(ctx, log, cli.Config, once, func(ctx context.Context) error {
		return cmd.runSession(ctx, log, cli, tr)
	})

	// Run ends here; stop the config manager too.
	stopMonitor()
	if gerr := g.Wait(); err == nil && gerr != nil {
		log.ErrorContext(ctx, "monitor error", "err", gerr)
		err = gerr
	}
	return err
}

// sessionTracing starts tracing for the first session and shuts it down at
// the end of Run.
type sessionTracing struct {
	cli        *ClientCmd
	log        *slog.Logger
	started    bool
	shutdownFn tracing.TpShutdownFunc
}

func (t *sessionTracing) init(ctx context.Context) {
	if t.started {
		return
	}
	t.started = true

	fn, err := InitTracing(ctx, t.cli.DeployEnv, t.cli.Config)
	if err != nil {
		t.log.WarnContext(ctx, "tracing initialization failed", "err", err)
		return
	}
	t.shutdownFn = fn
}

func (t *sessionTracing) shutdown() {
	if t.shutdownFn == nil {
		return
	}
	if !t.cli.Config.HaveCertificate() {
		// if we don't have a certificate, don't try
		// to flush the buffered tracing data
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := t.shutdownFn(shutdownCtx); err != nil {
		t.log.WarnContext(shutdownCtx, "failed to shutdown tracing", "err", err)
	}
}

// runSession runs the API client, MQTT and the family loops until the
// monitor is deleted, ctx ends or one of them fails. It returns
// config.ErrMonitorDeleted when the monitor was deleted.
func (cmd *monitorCmd) runSession(ctx context.Context, log *slog.Logger, cli *ClientCmd, tr *sessionTracing) error {
	// tracing is set up on the outer ctx, so it outlives this session
	outerCtx := ctx

	// A deletion ends the session: it wakes the waits for activation and
	// certificates, and stops MQTT and both families.
	return runUntil(ctx, cli.Config, cli.Config.MonitorDeleted, config.ErrMonitorDeleted, func(ctx context.Context) error {
		return cmd.session(ctx, outerCtx, log, cli, tr)
	})
}

// session is runSession's work. Tracing starts on outerCtx.
func (cmd *monitorCmd) session(ctx, outerCtx context.Context, log *slog.Logger, cli *ClientCmd, tr *sessionTracing) error {
	err := cli.Config.WaitUntilLive(ctx)
	if err != nil {
		return fmt.Errorf("waiting for config: %w", err)
	}

	if checkDone(ctx) {
		log.DebugContext(ctx, "skipping monitor, context done")
		return nil
	}

	log.DebugContext(ctx, "WaitUntilLive done. continuing work", "haveCertificate", cli.Config.HaveCertificate())

	// Metrics are now handled via OpenTelemetry OTLP export

	// Wait for certificates to be loaded before setting up API client
	// This ensures we don't try to use the API without proper TLS authentication
	log.DebugContext(ctx, "waiting for certificates to be loaded before API setup")
	err = cli.Config.WaitUntilCertificatesLoaded(ctx)
	if checkDone(ctx) {
		return nil
	}
	if err != nil {
		log.WarnContext(ctx, "error waiting for certificates", "err", err)
		// Continue anyway - the API client will handle certificate errors
	}

	tr.init(outerCtx)

	ctx, api, err := api.Client(ctx, cli.Config.TLSName(), cli.Config)
	if err != nil {
		return fmt.Errorf("could not setup API: %w", err)
	}

	go func() {
		// this goroutine is just for logging; it's not in
		// the errgroup, so it won't block shutdown when the
		// other goroutines are done
		<-ctx.Done()
		log.Info("shutting down monitor", "name", cli.Config.TLSName())
	}()

	var works []func(ctx context.Context) error

	mqconfigger := checkconfig.NewConfigger(nil)

	// Shared across v4/v6 monitor goroutines and the MQTT client: when MQTT
	// reports session takeover, monitor loops pause so we don't submit
	// results while another client holds our session.
	takeoverState := mqttcm.NewTakeoverState()

	for _, is4 := range []bool{true, false} {
		if is4 && !cli.IPv4 {
			log.DebugContext(ctx, "skipping IPv4 monitor")
			continue
		}
		if !is4 && !cli.IPv6 {
			log.DebugContext(ctx, "skipping IPv6 monitor")
			continue
		}

		works = append(works, cmd.familyWork(log, is4, cli.Config, func(ctx context.Context, ipc config.IPConfig) error {
			err := cmd.runMonitor(ctx, ipc, is4, api, mqconfigger, cli.Config, takeoverState, cli.Debug)
			logger.FromContext(ctx).DebugContext(ctx, "monitor done", "err", err)
			return err
		}))
	}

	works = append(works, func(ctx context.Context) error {
		if cmd.SanityOnly || cmd.Once {
			log.DebugContext(ctx, "skipping mqtt client for once/sanity-only")
			return nil
		}
		// wait for the config to be loaded
		for mqconfigger.GetMQTTConfig() == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(DefaultConfigWait):
			}
		}
		log.InfoContext(ctx, "starting mqtt client", "name", cli.Config.TLSName())
		return runMQTTClient(ctx, cli, mqconfigger, takeoverState)
	})

	err = runFamilies(ctx, works...)
	// runFamily logged the advice for a deleted address
	if err != nil && !errors.Is(err, config.ErrMonitorDeleted) && !errors.Is(err, config.ErrAddressDeleted) {
		log.ErrorContext(ctx, "monitor error", "err", err)
	}
	return err
}

func runMQTTClient(ctx context.Context, cli *ClientCmd, mqconfigger checkconfig.ConfigGetter, takeoverState *mqttcm.TakeoverState) error {
	log := logger.FromContext(ctx)

	var mq *autopaho.ConnectionManager
	topics := mqttcm.NewTopics(cli.Config.Env())
	statusChannel := topics.Status(cli.Config.TLSName())

	{
		if mqcfg := mqconfigger.GetMQTTConfig(); mqcfg != nil && len(mqcfg.Host) > 0 {
			log := log.WithGroup("mqtt")

			mqc := monitor.NewMQClient(log, topics, mqconfigger)
			router := paho.NewStandardRouterWithDefault(func(m *paho.Publish) {
				log.Debug("mqtt message (unhandled)", "topic", m.Topic, "payload", m.Payload)
			})

			// Register explicit handler for request topics
			requestSubscription := topics.RequestSubscription(cli.Config.TLSName())
			router.RegisterHandler(requestSubscription, mqc.Handler)

			var err error
			mq, err = mqttcm.Setup(
				ctx, cli.Config.TLSName(), statusChannel,
				[]string{
					topics.RequestSubscription(cli.Config.TLSName()),
				}, router, mqconfigger, cli.Config, takeoverState,
			)
			if err != nil {
				return fmt.Errorf("mqtt: %w", err)
			}

			if err := awaitMQTTConnection(ctx, mq); err != nil {
				return err
			}
			if ctx.Err() != nil {
				// stopped before the connection came up; autopaho
				// stops with ctx
				return nil
			}

			mqc.SetMQ(mq)
		}
	}

	// Wait for context cancellation before disconnecting
	// This keeps the MQTT connection alive to receive and process messages
	<-ctx.Done()
	log.InfoContext(ctx, "MQTT client shutting down")

	if mq != nil {
		// ctx is cancelled by now; Disconnect waits for the connection to
		// close, up to DefaultMQTTWait.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultMQTTWait)
		defer cancel()
		if err := mq.Disconnect(dctx); err != nil {
			log.WarnContext(dctx, "Failed to disconnect MQTT", "err", err)
		}
	}

	return nil
}

// mqttConnector is the part of autopaho.ConnectionManager that
// awaitMQTTConnection uses.
type mqttConnector interface {
	AwaitConnection(ctx context.Context) error
}

// awaitMQTTConnection waits until mq is connected or ctx ends. A stop
// before the connection came up is not an error.
func awaitMQTTConnection(ctx context.Context, mq mqttConnector) error {
	if err := mq.AwaitConnection(ctx); err != nil && ctx.Err() == nil {
		return fmt.Errorf("mqtt connection error: %w", err)
	}
	return nil
}

// runMonitor runs one IP family's config loop and poll loop. debug is
// --debug, which keeps the OTLP log level at debug.
func (cmd *monitorCmd) runMonitor(ctx context.Context, ipc config.IPConfig, is4 bool, api apiv2connect.MonitorServiceClient, mqconfigger checkconfig.ConfigUpdater, appConfig config.AppConfig, takeoverState *mqttcm.TakeoverState, debug bool) error {
	log := logger.FromContext(ctx).With("monitor_ip", ipc.IP.String())

	log.InfoContext(ctx, "starting monitor")

	monconf := checkconfig.NewConfigger(nil)

	initialConfig := sync.WaitGroup{}
	initialConfig.Add(1)

	go func() {
		firstRun := true
		errors := 0

		for {
			configChangeWaiter := appConfig.WaitForConfigChange(ctx)

			if firstRun {
				log.InfoContext(ctx, "getting client configuration with BaseChecks for LocalOK", "errors", errors)
			}

			cfgresp, err := fetchConfig(ctx, ipc, api)
			var wait time.Duration
			wait, errors = nextConfigFetch(firstRun, errors, err, len(cfgresp.GetBaseChecks()))
			configChanged := configChangeWaiter.Done()
			if err != nil {
				if handleDeletedSignal(ctx, log, is4, err, appConfig) {
					// Recording the deletion changed the config. Don't
					// ask again for the deleted address while runFamily
					// or the session cancels ctx.
					configChanged = nil
				} else {
					log.WarnContext(ctx, "fetching config", "err", err, "monitor_ip", ipc.IP.String())
				}
			} else {
				log.DebugContext(ctx, "client config", "cfg", cfgresp)
				mqconfigger.SetConfigFromApi(cfgresp)
				monconf.SetConfigFromApi(cfgresp)

				// Apply OTLP log level from server config
				// Empty level means server has no preference, keep current setting
				if level := monconf.OtlpLogLevel(); level != "" {
					if parsed, apply, err := serverOTLPLevel(level, debug); err != nil {
						log.WarnContext(ctx, "invalid OTLP log level from server config",
							"level", level, "err", err)
					} else if apply {
						logger.SetOTLPLevel(parsed)
					}
					// Cache for next startup (even if invalid, so we can see server's intent)
					if err := appConfig.SetCachedOtlpLogLevel(level); err != nil {
						log.WarnContext(ctx, "failed to cache OTLP log level",
							"level", level, "err", err)
					}
				}

				if len(cfgresp.BaseChecks) == 0 {
					if firstRun {
						log.WarnContext(ctx, "configuration received but no BaseChecks available, waiting for complete config")
					} else {
						log.WarnContext(ctx, "configuration received without BaseChecks, keeping previous base checks")
					}
				} else if firstRun {
					log.InfoContext(ctx, "received valid configuration with BaseChecks, LocalOK can be initialized", "basecheck_count", len(cfgresp.BaseChecks))
					initialConfig.Done()
					firstRun = false
				}
			}

			select {
			case <-time.After(wait):
				configChangeWaiter.Cancel() // Clean up when timer triggers
			case <-configChanged:
				log.InfoContext(ctx, "HTTP config changed, triggering immediate gRPC config fetch")
				// Config changed, fetch immediately (continue loop with no wait)
			case <-ctx.Done():
				configChangeWaiter.Cancel() // Clean up on exit
				if firstRun {
					initialConfig.Done()
				}
				return
			}
		}
	}()

	initialConfig.Wait()

	if checkDone(ctx) {
		// config loading was cancelled, so we don't have a config with BaseChecks
		// yet which LocalOK and the monitoring loops need
		return nil
	}

	// LocalOK can now be safely created since we're guaranteed to have valid BaseChecks
	log.DebugContext(ctx, "setting up localok.NewLocalOK with validated configuration")
	localOK := localok.NewLocalOK(monconf)

	if cmd.SanityOnly {
		ok := localOK.Check(ctx)
		if ok {
			log.InfoContext(ctx, "local clock ok")
			return nil
		}
		log.WarnContext(ctx, "local clock not ok")
		return fmt.Errorf("health check failed")
	}

	ipVersion := metrics.IPVersion(is4)
	clearLocalCheckPause := func() {}

	loop := &pollLoop{
		log:      log,
		once:     cmd.Once,
		schedule: newPollSchedule(),
		sampler: &pollSampler{record: func(seconds float64, previous pollOutcome) {
			metrics.RecordGetServersPollInterval(ctx, ipVersion, seconds, string(previous))
		}},
		now:        time.Now,
		sleepUntil: sleepUntil,
		gates: func(ctx context.Context) (bool, bool) {
			return cmd.pollGates(ctx, is4, appConfig, takeoverState, log, clearLocalCheckPause)
		},
		localOK: localOK,
		batch: func(ctx context.Context, onPollStart func(time.Time)) (pollResult, error) {
			// todo: proxy monconf so we also set mqconfigger
			batchCtx, span := tracing.Start(ctx, "monitor-run")
			defer span.End()

			result, err := cmd.doMonitorBatch(batchCtx, ipc, api, monconf, onPollStart)
			if err != nil && !handleDeletedSignal(batchCtx, log, is4, err, appConfig) {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				log.ErrorContext(batchCtx, "batch processing", "err", err)
			}
			return result, err
		},
	}
	if !cmd.Once {
		clearLocalCheckPause = func() { metrics.ClearLocalCheckPaused(ipVersion) }
		defer clearLocalCheckPause()
		loop.reportLocalCheckPause = func(paused bool) { metrics.SetLocalCheckPaused(ipVersion, paused) }
	}

	return loop.run(ctx)
}

// serverOTLPLevel parses the OTLP log level from the server's config. It
// reports false for apply when debug (--debug) is set: --debug keeps OTLP
// at debug, whatever the server asks for.
func serverOTLPLevel(level string, debug bool) (parsed slog.Level, apply bool, err error) {
	parsed, err = logger.ParseLevel(level)
	if err != nil {
		return parsed, false, err
	}
	return parsed, !debug, nil
}

// nextConfigFetch returns how long the config loop waits before the next
// GetConfig, and the count of failed fetches including this one. firstRun
// is true until a config with base checks has arrived; until then a config
// without base checks counts as a failed fetch, since nothing is monitored
// without them.
func nextConfigFetch(firstRun bool, failures int, err error, baseChecks int) (time.Duration, int) {
	errorInterval := DefaultFetchInterval / 3
	if err == nil && (baseChecks > 0 || !firstRun) {
		return DefaultFetchInterval, failures
	}
	failures++
	if !firstRun {
		return errorInterval, failures
	}
	return min(DefaultErrorRetryBase*time.Duration(failures), errorInterval), failures
}

// pollGates waits while the protocol is inactive or another client holds
// our MQTT session. It reports whether it waited, and false for ok when
// ctx ended.
func (cmd *monitorCmd) pollGates(ctx context.Context, is4 bool, appConfig agentState, takeoverState *mqttcm.TakeoverState, log *slog.Logger, onWait func()) (paused, ok bool) {
	_, paused, ok = cmd.waitForProtocolActivation(ctx, is4, appConfig, log, onWait)
	if !ok {
		return paused, false
	}

	// While another client appears to hold our MQTT session, submitting
	// NTP results would duplicate that client's work.
	if takeoverState.InBackoff() {
		onWait()
		log.WarnContext(ctx, "pausing NTP work: MQTT session takeover backoff active")
		if err := takeoverState.WaitRecovered(ctx); err != nil {
			return true, false
		}
		log.InfoContext(ctx, "resuming NTP work after MQTT recovery")
		paused = true
	}
	return paused, true
}

func fetchConfig(ctx context.Context, ipc config.IPConfig, api apiv2connect.MonitorServiceClient) (*apiv2.GetConfigResponse, error) {
	cfgctx, cfgcancel := context.WithTimeout(ctx, 35*time.Second)
	defer cfgcancel()
	log := logger.FromContext(ctx)

	if ipc.IP == nil {
		log.ErrorContext(ctx, "not configured")
		return nil, fmt.Errorf("not configured")
	}

	cfgresp, err := api.GetConfig(cfgctx,
		&apiv2.GetConfigRequest{MonId: ipc.IP.String()})

	// Record RPC request metric
	if metrics.RPCRequests != nil {
		statusCode := "success"
		if err != nil {
			statusCode = "error"
		}
		metrics.RPCRequests.Add(ctx, 1,
			metric.WithAttributes(
				attribute.String("type", "config"),
				attribute.String("status_code", statusCode),
			))
	}

	if err != nil || cfgresp == nil {
		if err == nil {
			// A nil response with no error would otherwise be returned as
			// (nil, nil) and the caller would use it as a valid config.
			err = fmt.Errorf("empty configuration response")
		}
		_, deleted := monitorDeletedDetail(err)
		switch {
		case deleted:
			// the caller records the deletion and says so once
		case strings.Contains(err.Error(), "tls: expired certificate"):
			log.ErrorContext(ctx, "TLS certificate error - check server certificate validity", "err", err, "monitor_ip", ipc.IP.String())
		default:
			log.ErrorContext(ctx, "could not get config, http error", "err", err, "monitor_ip", ipc.IP.String())
		}
		return nil, err
	}
	if ip := cfgresp.GetIP(); ip.Is4() != ipc.IP.Is4() {
		return nil, fmt.Errorf("configuration IP %s does not match monitor IP family", ip)
	}
	return cfgresp, nil
}

// doMonitorBatch gets a batch of servers, checks them and submits the
// results. onPollStart, if set, is called just before GetServers. The
// result describes the attempt even when an error is returned.
func (cmd *monitorCmd) doMonitorBatch(ctx context.Context, ipc config.IPConfig, api apiv2connect.MonitorServiceClient, cfgStore checkconfig.ConfigProvider, onPollStart func(time.Time)) (pollResult, error) {
	log := logger.FromContext(ctx)

	var result pollResult
	result.StartedAt = time.Now()
	if onPollStart != nil {
		onPollStart(result.StartedAt)
	}

	serverlist, err := api.GetServers(
		ctx,
		&apiv2.GetServersRequest{
			MonId: ipc.IP.String(),
		},
	)

	// Record RPC request metric
	if metrics.RPCRequests != nil {
		statusCode := "success"
		if err != nil {
			statusCode = "error"
		}
		metrics.RPCRequests.Add(ctx, 1,
			metric.WithAttributes(
				attribute.String("type", "getServers"),
				attribute.String("status_code", statusCode),
			))
	}

	if err != nil {
		return result, fmt.Errorf("getting server list: %w", err)
	}

	if serverlist.Config != nil {
		if ip := serverlist.Config.GetIP(); ip.Is4() != ipc.IP.Is4() {
			return result, fmt.Errorf("server list configuration IP %s does not match monitor IP family", ip)
		}
		if len(serverlist.Config.BaseChecks) == 0 {
			log.WarnContext(ctx, "server list configuration received without BaseChecks, keeping previous base checks")
		}
		cfgStore.SetConfigFromApi(serverlist.Config)
	}

	result.IdleInitialDelay, result.MinPollInterval = pollHints(ctx, log, serverlist)

	if len(serverlist.Servers) == 0 {
		// no error, just no servers
		return result, nil
	}

	batchID := ulid.ULID{}
	if err := batchID.UnmarshalText(serverlist.BatchId); err != nil {
		return result, fmt.Errorf("failed to unmarshal batch ID: %w", err)
	}

	result.HasWork = true

	log = log.With("batchID", batchID.String())

	otrace.SpanFromContext(ctx).SetAttributes(attribute.String("batchID", batchID.String()))

	log.DebugContext(ctx, "processing", "server_count", len(serverlist.Servers))

	if cmd.Once {
		serverlist.Servers = limitOnceBatch(serverlist.Servers)
	}

	statuses := []*apiv2.ServerStatus{}

	wg := sync.WaitGroup{}

	mu := sync.Mutex{}

	for _, s := range serverlist.Servers {

		wg.Add(1)

		go func(s *netip.Addr, trace bool, ticket []byte) {
			defer wg.Done()

			if trace {
				// todo: get psuedo lock from channel to manage parallel traceroutes

				tr, err := traceroute.New(*s)
				if err != nil {
					log.Error("traceroute", "err", err)
					return
				}
				if err := tr.Start(ctx); err != nil {
					log.Error("traceroute start failed", "err", err)
					return
				}
				x, err := tr.ReadAll()
				if err != nil {
					// ReadAll returns the lines it did get alongside the
					// error; keep them for debugging the failure.
					log.Error("traceroute", "err", err, "output", x)
					return
				}

				log.Info("traceroute", "output", x)

				return
			}

			status, _, err := monitor.CheckHost(ctx, s, cfgStore.GetConfig())
			if status == nil {
				status = &apiv2.ServerStatus{
					NoResponse: true,
				}
				status.SetIP(s)
			}
			status.Ticket = ticket
			if err != nil {
				log.Info("ntp error", "server", s, "err", err)
				if strings.HasPrefix(err.Error(), "network:") {
					status.NoResponse = true
				}
				status.Error = err.Error()
			}
			status.Ts = timestamppb.Now()

			mu.Lock()
			defer mu.Unlock()
			statuses = append(statuses, status)
		}(s.IP(), s.Trace, s.Ticket)
	}

	wg.Wait()

	list := &apiv2.SubmitResultsRequest{
		MonId:   ipc.IP.String(),
		Version: 4,
		List:    statuses,
		BatchId: serverlist.BatchId,
	}

	r, err := api.SubmitResults(ctx, list)

	// Record RPC request metric
	if metrics.RPCRequests != nil {
		statusCode := "success"
		if err != nil || (r != nil && !r.Ok) {
			statusCode = "error"
		}
		metrics.RPCRequests.Add(ctx, 1,
			metric.WithAttributes(
				attribute.String("type", "submitResults"),
				attribute.String("status_code", statusCode),
			))
	}

	if err != nil {
		return result, fmt.Errorf("SubmitResults: %w", err)
	}
	if !r.Ok {
		return result, fmt.Errorf("SubmitResults not okay")
	}

	result.Count = len(statuses)
	return result, nil
}

// onceBatchSize is the most servers a --once run checks.
const onceBatchSize = 10

// limitOnceBatch limits a --once run's batch to onceBatchSize servers;
// it's a test, so it does less work.
func limitOnceBatch(servers []*apiv2.Server) []*apiv2.Server {
	if len(servers) > onceBatchSize {
		return servers[:onceBatchSize]
	}
	return servers
}

// waitForProtocolActivation waits until the IPv4 or IPv6 protocol is
// live and returns its current config. It reports whether it had to
// wait, and false for ok when ctx ended.
func (cmd *monitorCmd) waitForProtocolActivation(ctx context.Context, is4 bool, st agentState, log *slog.Logger, onWait func()) (ipc config.IPConfig, waited, ok bool) {
	// Pick the family from is4, not from an IPConfig: a reloaded config
	// can lack an IP.
	if ipc = familyConfig(st, is4); ipc.IsLive() {
		return ipc, false, true
	}

	onWait()
	if !ipc.IsDeleted() {
		// a deleted family was reported by the caller
		log.InfoContext(ctx, familyName(is4)+" status is "+statusName(ipc)+", waiting for activation")
	}

	// keep the config that was live: one read again could have lost its
	// address already
	var live config.IPConfig
	if !st.WaitFor(ctx, func() bool {
		live = familyConfig(st, is4)
		return live.IsLive()
	}) {
		log.DebugContext(ctx, "context cancelled while waiting for activation")
		return ipc, true, false
	}
	ipc = live
	log.InfoContext(ctx, "protocol is now active")
	return ipc, true, true
}

func checkDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}
