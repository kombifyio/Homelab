//go:build !linux

package guardtelemetry

import "context"

type unsupportedAbuseProbe struct{}

// NewHostAbuseProbe returns a no-op probe on non-Linux hosts so Darwin and
// Windows Guard builds remain clean and error-free.
func NewHostAbuseProbe() AbuseProbe { return unsupportedAbuseProbe{} }

// NewProcAbuseProbe returns a no-op probe on non-Linux hosts.
func NewProcAbuseProbe(string) AbuseProbe { return unsupportedAbuseProbe{} }

func (unsupportedAbuseProbe) Sample(context.Context) (AbuseRawSample, error) {
	return AbuseRawSample{Supported: false}, nil
}
