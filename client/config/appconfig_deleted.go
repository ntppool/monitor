package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"go.ntppool.org/common/logger"
	"go.ntppool.org/monitor/client/metrics"
	"go.ntppool.org/monitor/ntpdb"
)

var (
	// ErrMonitorDeleted is returned when the monitor was deleted on the server.
	ErrMonitorDeleted = errors.New("monitor deleted")
	// ErrAddressDeleted is returned when one of the monitor's addresses was
	// deleted on the server.
	ErrAddressDeleted = errors.New("monitor address deleted")
)

// MonitorDeletedMarker records that the whole monitor was deleted. It only
// applies for the API key it was set under.
type MonitorDeletedMarker struct {
	At        time.Time
	TLSName   string
	APIKeySum string // hex SHA-256 of the API key
}

func apiKeySum(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

// IsDeleted is true when the address exists and its status is deleted.
func (ipc IPConfig) IsDeleted() bool {
	if ipc.IP == nil || !ipc.IP.IsValid() {
		return false
	}
	return ipc.Status == ntpdb.MonitorsStatusDeleted
}

// monitorDeletedLocked reports the marker if it applies to the current API
// key. The caller holds ac.lock.
func (ac *appConfig) monitorDeletedLocked() (MonitorDeletedMarker, bool) {
	m := ac.Data.MonitorDeleted
	if m == nil || m.APIKeySum != apiKeySum(ac.API.APIKey) {
		return MonitorDeletedMarker{}, false
	}
	return *m, true
}

// setMonitorDeletedLocked sets the marker unless one applies already, and
// reports whether it set one. The caller holds ac.lock for writing.
func (ac *appConfig) setMonitorDeletedLocked(tlsName string) bool {
	if _, ok := ac.monitorDeletedLocked(); ok {
		return false
	}
	ac.Data.MonitorDeleted = &MonitorDeletedMarker{
		At:        time.Now(),
		TLSName:   tlsName,
		APIKeySum: apiKeySum(ac.API.APIKey),
	}
	return true
}

// clearStaleMarkerLocked drops a marker that was set under another API key
// and reports whether it did. The caller holds ac.lock for writing.
func (ac *appConfig) clearStaleMarkerLocked() bool {
	if ac.Data.MonitorDeleted == nil {
		return false
	}
	if _, ok := ac.monitorDeletedLocked(); ok {
		return false
	}
	ac.Data.MonitorDeleted = nil
	return true
}

// MonitorDeleted returns the marker, and true only when it was set under the
// current API key.
func (ac *appConfig) MonitorDeleted() (MonitorDeletedMarker, bool) {
	ac.lock.RLock()
	defer ac.lock.RUnlock()
	return ac.monitorDeletedLocked()
}

// AddressDeleted reports whether the IPv4 (is4) or IPv6 address is deleted.
func (ac *appConfig) AddressDeleted(is4 bool) bool {
	if is4 {
		return ac.IPv4().IsDeleted()
	}
	return ac.IPv6().IsDeleted()
}

// statusByFamily returns the status of each family that has a valid IP, keyed
// by ip_version. Both families report deleted while the marker applies.
func (ac *appConfig) statusByFamily() map[string]string {
	ac.lock.RLock()
	defer ac.lock.RUnlock()

	_, monitorDeleted := ac.monitorDeletedLocked()
	out := make(map[string]string, 2)
	for _, f := range []struct {
		is4 bool
		ipc IPConfig
	}{{true, ac.Data.IPv4}, {false, ac.Data.IPv6}} {
		if f.ipc.IP == nil || !f.ipc.IP.IsValid() {
			continue
		}
		status := string(f.ipc.Status)
		if monitorDeleted {
			status = string(ntpdb.MonitorsStatusDeleted)
		}
		out[metrics.IPVersion(f.is4)] = status
	}
	return out
}

// MarkMonitorDeleted records that the monitor was deleted, unless a marker
// applies already. It saves state.json and then notifies config watchers, so
// a watcher that reloads from disk sees the marker.
func (ac *appConfig) MarkMonitorDeleted(ctx context.Context, tlsName string) error {
	ac.lock.Lock()
	set := ac.setMonitorDeletedLocked(tlsName)
	ac.lock.Unlock()

	if !set {
		return nil
	}
	logger.FromContext(ctx).DebugContext(ctx, "monitor marked deleted", "tls_name", tlsName)

	err := ac.save()
	ac.notifyConfigChange()
	return err
}

// Reload loads state.json and the HTTP config again.
func (ac *appConfig) Reload(ctx context.Context) error {
	return ac.load(ctx)
}

// WaitFor returns true as soon as cond holds, and false when ctx ends. cond
// is checked after the config change waiter is registered, so a change
// between the check and the wait is not missed.
func (ac *appConfig) WaitFor(ctx context.Context, cond func() bool) bool {
	for {
		waiter := ac.WaitForConfigChange(ctx)
		if cond() {
			waiter.Cancel()
			return true
		}
		select {
		case <-ctx.Done():
			waiter.Cancel()
			return false
		case <-waiter.Done():
			waiter.Cancel()
		}
	}
}
