package server

import (
	"fmt"
	"time"

	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
)

const (
	// DefaultIdleInitialDelay is the idle hint when none is configured. It
	// matches the agent's own starting delay.
	DefaultIdleInitialDelay = 3 * time.Second
	// MaxPollHint is the largest poll hint; agents ignore larger values.
	MaxPollHint = 120 * time.Second
)

// ValidatePollSettings checks the GetServers poll hints. The idle delay
// must be 1ms to MaxPollHint and the partial-batch interval 0 to
// MaxPollHint, both in whole milliseconds.
func ValidatePollSettings(idle, partial time.Duration) error {
	if err := validatePollHint(idle, time.Millisecond); err != nil {
		return fmt.Errorf("idle initial delay: %w", err)
	}
	if err := validatePollHint(partial, 0); err != nil {
		return fmt.Errorf("partial batch poll interval: %w", err)
	}
	return nil
}

func validatePollHint(d, minimum time.Duration) error {
	if d < minimum || d > MaxPollHint {
		return fmt.Errorf("%v is outside %v to %v", d, minimum, MaxPollHint)
	}
	if d%time.Millisecond != 0 {
		return fmt.Errorf("%v is not a whole number of milliseconds", d)
	}
	return nil
}

// applyPollDefaults sets an unset idle delay to DefaultIdleInitialDelay and
// validates the poll hints.
func (cfg *Config) applyPollDefaults() error {
	if cfg.IdleInitialDelay == 0 {
		cfg.IdleInitialDelay = DefaultIdleInitialDelay
	}
	return ValidatePollSettings(cfg.IdleInitialDelay, cfg.PartialBatchPollInterval)
}

// setPollHints sets the poll hint for the batch in resp and counts the
// batch by outcome. limit is the batch limit of the query that filled it.
func (srv *Server) setPollHints(resp *apiv2.GetServersResponse, limit int32, ipVersion string) {
	var outcome string
	switch n := len(resp.Servers); {
	case n == 0:
		outcome = "empty"
		resp.IdleInitialDelayMs = uint32(srv.cfg.IdleInitialDelay.Milliseconds())
	case n < int(limit):
		outcome = "partial"
		resp.MinPollIntervalMs = uint32(srv.cfg.PartialBatchPollInterval.Milliseconds())
	default:
		outcome = "full"
	}
	srv.m.GetServersBatches.WithLabelValues(ipVersion, outcome).Inc()
}
