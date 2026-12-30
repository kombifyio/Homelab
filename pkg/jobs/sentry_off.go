//go:build kombify_full_local

package jobs

import (
	"context"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// The Full Local build (tag kombify_full_local) has no error-reporting client:
// jobs run without scopes, breadcrumbs or captured errors.

func withJobSentryScope(ctx context.Context, _ *Job) (context.Context, func(error)) {
	return ctx, func(error) {}
}

func breadcrumbStep(context.Context, string, string, map[string]interface{}) {}

func captureJobError(context.Context, error, map[string]interface{}) {}

func observeDriftLinkFailure(context.Context, *DriftCheckConfig, *Job, string) {}

func ObserveMissingCloudAddress(context.Context, *controlplane.ServerRuntime) {}
