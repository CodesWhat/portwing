// SPDX-License-Identifier: MIT

package server

// metricsCredentialVerifier is the verifier behind GET and HEAD /metrics when
// PORTWING_METRICS_AUTH_FILE is set. It accepts the read-only metrics
// credential or whatever the standard verifier accepts, so scrapers already
// using the standard bearer keep working. It is installed on that one route;
// every other route keeps the standard verifier alone, so the metrics
// credential is refused there through the ordinary 401 path.
//
// A cold TOKEN_HASH derivation is only ever run for a value that is not the
// metrics credential: the cheap raw comparison goes first. For a locked-out
// source that comparison is charged to its ordinary comparison allowance, and
// the cold recovery is reserved only when the request falls through to the
// control verifier.
type metricsCredentialVerifier struct {
	metrics  *rawTokenVerifier
	standard tokenVerifier // nil when only Ed25519 keys are configured
}

func newMetricsCredentialVerifier(credential string, standard tokenVerifier) *metricsCredentialVerifier {
	return &metricsCredentialVerifier{metrics: newRawTokenVerifier(credential), standard: standard}
}

func (v *metricsCredentialVerifier) Verify(token string) bool {
	if v.metrics.Verify(token) {
		return true
	}
	return v.standard != nil && v.standard.Verify(token)
}

func (v *metricsCredentialVerifier) VerifyWithCapacity(token string) (bool, bool) {
	if v.metrics.Verify(token) {
		return true, true
	}
	if v.standard == nil {
		return false, true
	}
	return verifyTokenWithCapacity(v.standard, token)
}

func (v *metricsCredentialVerifier) wouldDerive() bool {
	cold, ok := v.standard.(coldTokenVerifier)
	return ok && cold.wouldDerive()
}

// verifyCheap is the raw metrics comparison alone. The middleware runs it first,
// under the locked-out source's comparison allowance.
func (v *metricsCredentialVerifier) verifyCheap(token string) bool {
	return v.metrics.Verify(token)
}

// verifyRecovery is the control verifier's cold recovery. The metrics
// credential is not accepted here: the middleware has already compared it
// cheaply, and a scrape must not spend, or succeed under, the recovery
// reserved for the control credential.
func (v *metricsCredentialVerifier) verifyRecovery(token string) (bool, bool) {
	if cold, ok := v.standard.(coldTokenVerifier); ok {
		return cold.verifyRecovery(token)
	}
	return false, true
}
