package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"go.ntppool.org/common/logger"
	apitls "go.ntppool.org/monitor/api/tls"
)

// certificateRenewalThreshold defines when to renew certificates as a fraction of their lifetime
const certificateRenewalThreshold = 1.0 / 3.0

// CertificateDates returns NotBefore, NotAfter and the remaining validity
func (ac *appConfig) CertificateDates() (time.Time, time.Time, time.Duration, error) {
	ac.lock.RLock()
	defer ac.lock.RUnlock()

	if ac.tlsCert == nil || ac.tlsCert.Leaf == nil {
		return time.Time{}, time.Time{}, 0, apitls.ErrNoCertificate
	}

	c := ac.tlsCert.Leaf

	return c.NotBefore, c.NotAfter, time.Until(c.NotAfter), nil
}

// checkCertificateValidity checks if the certificate is
// valid and how long until it needs renewal
func (ac *appConfig) checkCertificateValidity(ctx context.Context) (bool, time.Duration, error) {
	log := logger.FromContext(ctx)
	notBefore, notAfter, _, err := ac.CertificateDates()
	if err != nil {
		return false, 0, err
	}

	if name, ok := ac.certificateOtherName(); ok {
		log.InfoContext(ctx, "certificate is for another monitor name",
			"cert_name", name, "tls_name", ac.TLSName())
		return false, 0, nil
	}

	duration := notAfter.Sub(notBefore)
	renewThresholdDuration := time.Duration(float64(duration) * certificateRenewalThreshold)
	renewAfter := notAfter.Add(-renewThresholdDuration)

	log.DebugContext(ctx, "certificate validity", "notBefore", notBefore, "notAfter", notAfter, "renewAfter", renewAfter, "duration", duration)

	if time.Now().After(renewAfter) {
		// check again in 2 hours if the certificate is not valid
		// todo: revisit why this is being returned at all
		maxTime := time.Hour * 2
		delay := renewThresholdDuration
		if delay > maxTime {
			delay = maxTime
		}
		return false, delay, nil
	}

	return true, time.Until(renewAfter) + time.Second*1, nil
}

// CheckCertificateValidity is the public wrapper for checkCertificateValidity
func (ac *appConfig) CheckCertificateValidity(ctx context.Context) (bool, time.Duration, error) {
	return ac.checkCertificateValidity(ctx)
}

// certificateOtherName reports the name of the loaded certificate when
// TLSName is set and the certificate is for another name.
func (ac *appConfig) certificateOtherName() (string, bool) {
	ac.lock.RLock()
	defer ac.lock.RUnlock()

	tlsName := ac.Data.TLSName
	if tlsName == "" || ac.tlsCert == nil || ac.tlsCert.Leaf == nil {
		return "", false
	}
	leaf := ac.tlsCert.Leaf
	if leaf.Subject.CommonName == tlsName || slices.Contains(leaf.DNSNames, tlsName) {
		return "", false
	}
	return leaf.Subject.CommonName, true
}

// dropCertificate removes the certificate files, the loaded certificate and
// the JWT token, so nothing from the previous registration is used again.
func (ac *appConfig) dropCertificate(ctx context.Context) error {
	log := logger.FromContext(ctx)

	var firstErr error
	for _, f := range []string{"cert.pem", "key.pem"} {
		if err := os.Remove(ac.stateFilePrefix(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.ErrorContext(ctx, "failed to remove certificate file", "file", f, "err", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	ac.lock.Lock()
	ac.tlsCert = nil
	ac.lock.Unlock()
	ac.clearJWTToken()

	return firstErr
}

// resetRegistration switches to apiKey. When the key changes from a
// non-empty prevAPIKey, the registration of prevAPIKey ends: its
// certificate files, the loaded certificate and the JWT token are dropped
// first, and only then is apiKey set. For SetAPIKey a failed drop leaves
// the key unchanged; load has set the key from state.json already, and
// a later load doesn't try the drop again. A different API key is a new registration, possibly
// with a new TLS name: its certificate comes from the api, not from the
// files of the previous one. A deletion marker that doesn't apply to
// apiKey is cleared; resetRegistration reports whether it cleared one.
// The caller holds loadMu.
func (ac *appConfig) resetRegistration(ctx context.Context, prevAPIKey, apiKey string) (bool, error) {
	if prevAPIKey != "" && prevAPIKey != apiKey {
		if err := ac.dropCertificate(ctx); err != nil {
			return false, fmt.Errorf("dropping certificate for the previous API key: %w", err)
		}
	}

	ac.lock.Lock()
	defer ac.lock.Unlock()
	ac.API.APIKey = apiKey
	return ac.clearStaleMarkerLocked(), nil
}
