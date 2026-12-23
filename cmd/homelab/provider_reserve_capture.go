//go:build !kombify_full_local

package main

import "github.com/getsentry/sentry-go"

// captureProviderReserveLow sends one event with the size, provider names and
// reason codes only.
func captureProviderReserveLow(offering, available, missing string) {
	hub := sentry.CurrentHub().Clone()
	if hub.Client() == nil {
		return // self-hosted no-op path (empty SENTRY_DSN)
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.Clear()
		scope.SetLevel(sentry.LevelError)
		scope.SetTag("component", "provider-reserve")
		scope.SetTag("offering", offering)
		scope.SetTag("available", available)
		scope.SetTag("missing", missing)
		scope.SetFingerprint([]string{"managed_provider_reserve_low", offering})
		hub.CaptureMessage("managed_provider_reserve_low")
	})
}

// captureManagedHomeUnreachable sends one event with the lease id, provider
// name and reason code only. One lease stays one issue.
func captureManagedHomeUnreachable(leaseID, providerID, reason string) {
	hub := sentry.CurrentHub().Clone()
	if hub.Client() == nil {
		return // self-hosted no-op path (empty SENTRY_DSN)
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.Clear()
		scope.SetLevel(sentry.LevelError)
		scope.SetTag("component", "managed-home-access")
		scope.SetTag("lease", leaseID)
		scope.SetTag("provider", providerID)
		scope.SetTag("reason", reason)
		scope.SetFingerprint([]string{"managed_home_unreachable", leaseID})
		hub.CaptureMessage("managed_home_unreachable")
	})
}
