package metrics

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"go.ntppool.org/common/metrics"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	// New counters
	ServersChecked metric.Int64Counter
	NTPQueriesSent metric.Int64Counter
	RPCRequests    metric.Int64Counter

	// GetServersPollInterval is the seconds between GetServers starts,
	// by ip_version and the outcome of the earlier attempt
	// (previous_outcome: empty, work or error).
	GetServersPollInterval metric.Float64Histogram

	setupOnce sync.Once
	setupErr  error
)

type LocalCheckResult struct {
	OK        bool
	CheckTime time.Time
}

var localChecks = struct {
	sync.RWMutex
	byIPVersion map[string]map[string]LocalCheckResult
	paused      map[string]int64
}{
	byIPVersion: make(map[string]map[string]LocalCheckResult),
	paused:      make(map[string]int64),
}

// IPVersion is the ip_version attribute value: "v4" for IPv4, else "v6".
func IPVersion(is4 bool) string {
	if is4 {
		return "v4"
	}
	return "v6"
}

// RecordGetServersPollInterval records the seconds between two GetServers
// starts, labeled with how the earlier attempt ended.
func RecordGetServersPollInterval(ctx context.Context, ipVersion string, seconds float64, previousOutcome string) {
	if GetServersPollInterval == nil {
		return
	}
	GetServersPollInterval.Record(ctx, seconds, metric.WithAttributes(
		attribute.String("ip_version", ipVersion),
		attribute.String("previous_outcome", previousOutcome),
	))
}

// SetLocalCheckResults replaces the observations for one IP family.
// The caller gives up ownership of results.
func SetLocalCheckResults(ipVersion string, results map[string]LocalCheckResult) {
	localChecks.Lock()
	defer localChecks.Unlock()
	localChecks.byIPVersion[ipVersion] = results
}

// SetLocalCheckPaused records whether the local check is blocking polling.
func SetLocalCheckPaused(ipVersion string, paused bool) {
	localChecks.Lock()
	defer localChecks.Unlock()
	var state int64
	if paused {
		state = 1
	}
	localChecks.paused[ipVersion] = state
}

// ClearLocalCheckPaused stops reporting the state when polling is inactive.
func ClearLocalCheckPaused(ipVersion string) {
	localChecks.Lock()
	defer localChecks.Unlock()
	delete(localChecks.paused, ipVersion)
}

// InitInstruments initializes all metric instruments for the client.
// This function is safe to call multiple times - it will only initialize once.
func InitInstruments() error {
	setupOnce.Do(func() {
		setupErr = initializeInstruments()
	})
	return setupErr
}

func initializeInstruments() error {
	log := slog.Default()
	meter := metrics.GetMeter("monitor.client")

	// Existing metrics (converted from Prometheus)
	localCheckUp, err := meter.Int64ObservableGauge("monitor.local_check_up",
		metric.WithDescription("Local NTP check status (1=up, 0=down)"))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create LocalCheckUp gauge", "err", err)
		return err
	}

	localCheckTime, err := meter.Int64ObservableGauge("monitor.local_check_time",
		metric.WithDescription("Last local NTP check timestamp"))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create LocalCheckTime gauge", "err", err)
		return err
	}
	localCheckPaused, err := meter.Int64ObservableGauge("monitor.local_check_paused",
		metric.WithDescription("Local NTP check is blocking server polling (1=paused, 0=allowed)"))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create local check pause gauge", "err", err)
		return err
	}
	// Observable gauges export only the current host set. Synchronous gauges
	// with cumulative temporality keep exporting old values for removed hosts.
	_, err = meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		localChecks.RLock()
		defer localChecks.RUnlock()
		for ipVersion, results := range localChecks.byIPVersion {
			for host, result := range results {
				var up int64
				if result.OK {
					up = 1
				}
				attrs := metric.WithAttributes(attribute.String("host", host), attribute.String("ip_version", ipVersion))
				observer.ObserveInt64(localCheckUp, up, attrs)
				observer.ObserveInt64(localCheckTime, result.CheckTime.Unix(), attrs)
			}
		}
		for ipVersion, paused := range localChecks.paused {
			observer.ObserveInt64(localCheckPaused, paused, metric.WithAttributes(attribute.String("ip_version", ipVersion)))
		}
		return nil
	}, localCheckUp, localCheckTime, localCheckPaused)
	if err != nil {
		return err
	}

	// SSLCertExpiry is created as a placeholder - callback registration happens in appconfig_manager.go
	// SSLCertExpiry will be created with callback in the config manager
	// We can't create it here because we need access to the appConfig instance

	// New counters
	ServersChecked, err = meter.Int64Counter("monitor.servers_checked_total",
		metric.WithDescription("Total number of NTP servers checked"))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create ServersChecked counter", "err", err)
		return err
	}

	NTPQueriesSent, err = meter.Int64Counter("monitor.ntp_queries_sent_total",
		metric.WithDescription("Total number of NTP queries sent"))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create NTPQueriesSent counter", "err", err)
		return err
	}

	RPCRequests, err = meter.Int64Counter("monitor.rpc_requests_total",
		metric.WithDescription("Total number of RPC requests made"))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create RPCRequests counter", "err", err)
		return err
	}

	GetServersPollInterval, err = meter.Float64Histogram("monitor.get_servers_poll_interval",
		metric.WithDescription("Seconds between GetServers starts, by the outcome of the earlier attempt"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.1, 0.5, 1, 2.1, 3, 3.9, 5, 10, 15, 30, 60, 84, 120, 156, 300))
	if err != nil {
		log.ErrorContext(context.Background(), "failed to create GetServersPollInterval histogram", "err", err)
		return err
	}

	log.Info("client metrics instruments initialized successfully")
	return nil
}
