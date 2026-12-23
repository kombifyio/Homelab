//go:build kombify_full_local

package datasubject

import "context"

// The Full Local build (tag kombify_full_local) has no error-reporting client;
// the failure is still logged.
func captureFailure(context.Context, string, string, string, string, string, map[string]string) {}
