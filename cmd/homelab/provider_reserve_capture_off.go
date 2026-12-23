//go:build kombify_full_local

package main

// The Full Local build has no error-reporting client; the reserve is logged.
func captureProviderReserveLow(string, string, string) {}

// captureManagedHomeUnreachable: a self-hosted Homelab has no managed servers.
func captureManagedHomeUnreachable(string, string, string) {}
