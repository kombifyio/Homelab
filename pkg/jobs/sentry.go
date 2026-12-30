//go:build !kombify_full_local

package jobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/observability"
	"github.com/getsentry/sentry-go"
	"github.com/kombifyio/homelab/pkg/providererrors"
	"github.com/kombifyio/homelab/pkg/secrets"
)

const (
	maxSentryTextBytes = 2 * 1024
	sentryValueField   = "value"
	sentryStackField   = "stack"
	sentryMessageField = "message"
	sentryErrorField   = "error"
	nodeTargetType     = "node"
	serverIDField      = "server_id"
	serviceIDField     = "service_id"
	stackKitField      = "stack_kit"
	sshUserField       = "ssh_user"
	healthTargetField  = "health_target"
)

var (
	sentryURLPattern          = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`)
	sentryEmailPattern        = regexp.MustCompile(`(?i)\b[A-Z0-9._%+\-]+@[A-Z0-9.\-]+\.[A-Z]{2,}\b`)
	sentryIPv4Pattern         = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	sentrySSHUserPattern      = regexp.MustCompile(`(?i)\bdial ([A-Za-z0-9._-]+)@`)
	sentryHealthTargetPattern = regexp.MustCompile(`(?i)\bhealth:([A-Za-z0-9._:-]+)`)
)

// withJobSentryScope clones a Sentry hub for the duration of one job execution,
// sets job-specific tags, and returns a finisher that captures any returned error
// and any recovered panic (passed as a *jobPanicError). With an empty SENTRY_DSN
// this is a cheap no-op.
//
// Usage:
//
//	ctx, finish := withJobSentryScope(ctx, job)
//	defer func() {
//		if rec := recover(); rec != nil {
//			finish(&jobPanicError{value: rec, stack: debug.Stack()})
//			panic(rec)
//		}
//		finish(err)
//	}()
func withJobSentryScope(ctx context.Context, job *Job) (context.Context, func(error)) {
	hub := sentry.CurrentHub().Clone()
	initial := job.Snapshot()
	hub.ConfigureScope(func(scope *sentry.Scope) {
		scope.SetTag("component", "jobs")
		scope.SetTag("job_type", string(initial.Type))
		scope.SetTag("job_id", initial.ID)
		scope.SetTag("transaction", fmt.Sprintf("job.%s", initial.Type))
		scope.SetContext("job", jobSentryContextSnapshot(initial))
		applyJobCorrelationTags(scope, job)
	})
	ctx = sentry.SetHubOnContext(ctx, hub)
	hub.AddBreadcrumb(&sentry.Breadcrumb{
		Type:     "default",
		Category: "job.start",
		Message:  fmt.Sprintf("job %s started", initial.ID),
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"job_id":   initial.ID,
			"job_type": string(initial.Type),
			"target":   initial.TargetID,
		},
	}, nil)
	finish := func(err error) {
		if jobPanic, ok := err.(*jobPanicError); ok {
			hub.WithScope(func(scope *sentry.Scope) {
				// The scope already carries the job context and tags from the job's start;
				// reading the job again here would take its lock while it may be mid-panic.
				scope.SetContext("panic", sentry.Context{
					sentryValueField: safeSentryText(fmt.Sprintf("%v", jobPanic.value)),
					sentryStackField: string(jobPanic.stack),
				})
				scope.SetLevel(sentry.LevelFatal)
				hub.CaptureMessage("job_panic")
			})
			flushSentryHub(hub)
			return
		}
		// A recurring job that fails on every run reports once per tenant and
		// hour: the shared error budget (tenant_id tag) deduplicates repeats.
		// A canceled job is no failure, a panic always is.
		var panicked *jobPanicError
		err = jobFailureForReporting(err)
		if err != nil && (!isJobContextCanceled(ctx) || errors.As(err, &panicked)) {
			hub.WithScope(func(scope *sentry.Scope) {
				scope.AddEventProcessor(groupJobException)
				scope.SetContext("job", jobSentryContext(job))
				applyJobErrorContext(scope, err)
				applyJobCorrelationTags(scope, job)
				applyErrorDerivedCorrelation(scope, err)
				var pe *ProvisionError
				if errors.As(err, &pe) {
					scope.SetTag("failed_step", safeSentryText(pe.Step))
					applyProviderErrorScope(scope, providererrors.ClassifyMessage(pe.Message+"\n"+pe.Details))
					scope.SetContext("provision_error", sentry.Context{
						stepField:          pe.Step,
						sentryMessageField: safeSentryText(pe.Message),
						"details":          safeSentryText(pe.Details),
					})
				} else {
					applyProviderErrorScope(scope, providererrors.Classify(err))
				}
				hub.CaptureException(errors.New(safeSentryText(err.Error())))
			})
			flushSentryHub(hub)
		}
	}
	return ctx, finish
}

// breadcrumbStep records a job-step transition so the Sentry timeline shows
// exactly which step ran (and how long it took to start) before any failure.
// data is optional context shown on the breadcrumb (e.g. lease_id, provider).
func breadcrumbStep(ctx context.Context, stepID, message string, data map[string]interface{}) {
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil {
		return
	}
	payload := safeJobCorrelationContext(data)
	payload[stepField] = safeSentryText(stepID)
	hub.AddBreadcrumb(&sentry.Breadcrumb{
		Type:     "default",
		Category: "job.step",
		Message:  safeSentryText(fmt.Sprintf("%s: %s", stepID, message)),
		Level:    sentry.LevelInfo,
		Data:     payload,
	}, nil)
}

// captureJobError reports a separate failure that the job handles without
// returning it, such as a failure to collect diagnostics. For an error that
// reaches the queue, leave a breadcrumb and let the job finisher report it
// once, with the final step and its redacted context.
func captureJobError(ctx context.Context, err error, extra map[string]interface{}) {
	err = jobFailureForReporting(err)
	if err == nil || isJobContextCanceled(ctx) {
		return
	}
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil {
		return
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.AddEventProcessor(groupJobException)
		if len(extra) > 0 {
			safeExtra := safeJobCorrelationContext(extra)
			scope.SetContext("job", sentry.Context(safeExtra))
			for _, key := range []string{
				stepField, leaseIDField, stackIDField, tenantIDField, providerField, reasonField,
				serverIDField, "reason_code", sshUserField, healthTargetField, stackKitField,
			} {
				if value, ok := safeExtra[key]; ok && value != nil {
					scope.SetTag(key, fmt.Sprintf("%v", value))
				}
			}
		}
		applyErrorDerivedCorrelation(scope, err)
		applyProviderErrorScope(scope, providererrors.Classify(err))
		hub.CaptureException(errors.New(safeSentryText(err.Error())))
	})
	flushSentryHub(hub)
}

// Group variable local paths and hostnames before applying the common
// 200-byte normalization budget to the already scrubbed exception.
var jobLocationPattern = regexp.MustCompile(`(?i)(?:^|[[:space:]=])(?:/[^[:space:]]+|(?:[a-z0-9-]+\.)+[a-z]{2,}\b)`)

// The SDK sees the same CaptureException frame for unrelated jobs. Keep its
// stack grouping but distinguish operations and normalized failures. The
// shared per-tenant budget uses the literal fingerprint before Sentry expands
// {{ default }}, so grouping by job type alone would hide distinct failures.
// The digest keeps the scrubbed message and step out of the grouping key.
func groupJobException(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if event == nil || len(event.Exception) == 0 || len(event.Fingerprint) != 0 || event.Tags["job_type"] == "" {
		return event
	}
	ex := event.Exception[len(event.Exception)-1]
	step := event.Tags["failed_step"]
	if step == "" {
		step = event.Tags[stepField]
	}
	// A deploy can stop before it persists its StackKit or provider. Recover
	// only allowlisted correlation fields from this execution's latest steps.
	latest := true
	for i := len(event.Breadcrumbs) - 1; i >= 0; i-- {
		b := event.Breadcrumbs[i]
		if b == nil || b.Category != "job.step" {
			continue
		}
		for _, key := range []string{stackKitField, providerField, tenantIDField, reasonField} {
			// A previous wait or diagnostic reason cannot explain a later step.
			if key == reasonField && (!latest || step == "" || b.Data[stepField] != step) {
				continue
			}
			if value, ok := b.Data[key].(string); ok && value != "" && event.Tags[key] == "" {
				event.Tags[key] = safeSentryText(value)
			}
		}
		latest = false
	}
	key := strings.Join([]string{
		event.Tags["job_type"], observability.NormalizeFingerprintText(step),
		ex.Type, observability.NormalizeFingerprintText(jobLocationPattern.ReplaceAllString(ex.Value, " [location]")),
	}, "\x00")
	event.Fingerprint = []string{"{{ default }}", "homelab.job", fmt.Sprintf("%x", sha256.Sum256([]byte(key)))}
	return event
}

// isJobContextCanceled reports whether the job itself was canceled, for example
// because its home is deleted or Homelab stops. A timeout, or a cancellation
// further down while the job is live, stays reportable.
func isJobContextCanceled(ctx context.Context) bool {
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

// applyJobErrorContext adds the redacted step, message and details a JobError
// carries. Its message alone is often generic ("Drift check failed"); the
// details name the cause.
func applyJobErrorContext(scope *sentry.Scope, err error) {
	var jobErr *JobError
	if scope == nil || !errors.As(err, &jobErr) || len(jobErr.Context) == 0 {
		return
	}
	fields := sentry.Context{}
	for _, key := range []string{stepField, sentryMessageField, "details"} {
		if value, ok := jobErr.Context[key].(string); ok && strings.TrimSpace(value) != "" {
			fields[key] = safeSentryText(value)
		}
	}
	if len(fields) > 0 {
		scope.SetContext("job_error", fields)
	}
}

func flushSentryHub(hub *sentry.Hub) {
	if hub == nil || hub.Client() == nil {
		return
	}
	hub.Flush(2 * time.Second)
}

func jobSentryContext(job *Job) sentry.Context {
	if job == nil {
		return sentry.Context{}
	}
	return jobSentryContextSnapshot(job.Snapshot())
}

func jobSentryContextSnapshot(job JobSnapshot) sentry.Context {
	ctx := sentry.Context{
		"job_id":           job.ID,
		"job_type":         string(job.Type),
		"target_type":      job.TargetType,
		"target_id":        job.TargetID,
		"state":            string(job.State),
		"step":             job.Step,
		sentryMessageField: safeSentryText(job.Message),
		"progress":         job.Progress,
		"attempts":         job.Attempts,
		"max_attempts":     job.MaxAttempts,
		sentryErrorField:   safeSentryText(job.Error),
		"error_details":    safeSentryText(job.ErrorDetails),
		"created_at":       job.CreatedAt,
		"started_at":       job.StartedAt,
		"completed_at":     job.CompletedAt,
	}
	for key, value := range jobCorrelationContextSnapshot(job) {
		ctx[key] = value
	}
	if len(job.Logs) > 0 {
		last := job.Logs[len(job.Logs)-1]
		ctx["last_log"] = sentry.Context{
			"timestamp":        last.Timestamp,
			"level":            last.Level,
			sentryMessageField: safeSentryText(last.Message),
		}
		ctx["log_count"] = len(job.Logs)
	}
	return ctx
}

func applyJobCorrelationTags(scope *sentry.Scope, job *Job) {
	if scope == nil || job == nil {
		return
	}
	for key, value := range jobCorrelationContext(job) {
		scope.SetTag(key, fmt.Sprintf("%v", value))
	}
}

func jobCorrelationContext(job *Job) map[string]interface{} {
	if job == nil {
		return nil
	}
	return jobCorrelationContextSnapshot(job.Snapshot())
}

func jobCorrelationContextSnapshot(job JobSnapshot) map[string]interface{} {
	values := map[string]interface{}{}
	targetType := strings.ToLower(strings.TrimSpace(job.TargetType))
	switch targetType {
	case "stack":
		values[stackIDField] = job.TargetID
	case nodeTargetType, "server":
		values[serverIDField] = job.TargetID
	case "service":
		values[serviceIDField] = job.TargetID
	}
	for _, key := range []string{
		stackIDField, serverIDField, serviceIDField, leaseIDField, tenantIDField,
		providerField, reasonField, "reason_code", "runtime_action_id", "request_id",
		"runtime_phase", "verification_status", sshUserField, healthTargetField, stackKitField,
	} {
		if _, exists := values[key]; exists {
			continue
		}
		if value := firstNonEmpty(stringFromMap(job.Result, key), stringFromMap(job.Payload, key)); value != "" {
			values[key] = safeSentryText(value)
		}
	}
	putCorrelationAlias(values, providerField,
		stringFromMap(job.Result, "lease_provider"),
		stringFromMap(job.Payload, "lease_provider"),
		stringFromMap(job.Result, "provider_id"),
		stringFromMap(job.Payload, "provider_id"),
	)
	putCorrelationAlias(values, sshUserField,
		stringFromMap(job.Result, metadataKeyRuntimeSSHUser),
		stringFromMap(job.Payload, metadataKeyRuntimeSSHUser),
	)
	bootstrap := mapFromInterface(job.Result["target_bootstrap"])
	putCorrelationAlias(values, "reason_code",
		stringFromMap(job.Result, "target_bootstrap_reason"),
		stringFromMap(bootstrap, "reason"),
	)
	putCorrelationAlias(values, healthTargetField,
		stringFromMap(bootstrap, healthTargetField),
		extractHealthTarget(job.Error),
		extractHealthTarget(job.ErrorDetails),
		extractHealthTarget(job.Message),
	)
	putCorrelationAlias(values, sshUserField, extractSSHUser(job.Error), extractSSHUser(job.ErrorDetails), extractSSHUser(job.Message))
	for key, value := range values {
		if strings.TrimSpace(fmt.Sprintf("%v", value)) == "" {
			delete(values, key)
		}
	}
	return values
}

func safeJobCorrelationContext(input map[string]interface{}) map[string]interface{} {
	if len(input) == 0 {
		return map[string]interface{}{}
	}
	allowed := map[string]bool{
		stepField: true, stackIDField: true, serverIDField: true, serviceIDField: true,
		leaseIDField: true, tenantIDField: true, providerField: true, reasonField: true,
		"reason_code": true, "runtime_action_id": true, "request_id": true,
		"runtime_phase": true, "verification_status": true, stackKitField: true,
		"waited_ms": true, "waited_pretty": true, sshUserField: true, healthTargetField: true,
		applyFailureField: true,
	}
	result := map[string]interface{}{}
	for key, value := range input {
		if !allowed[key] || value == nil {
			continue
		}
		switch typed := value.(type) {
		case string:
			result[key] = safeSentryText(typed)
		case bool, int, int32, int64, uint, uint32, uint64, float32, float64:
			result[key] = typed
		default:
			result[key] = safeSentryText(fmt.Sprintf("%v", typed))
		}
	}
	return result
}

func safeSentryText(value string) string {
	// Older pinned installers include container IDs and unit names here.
	if lower := strings.ToLower(value); strings.Contains(lower, stackKitHostPreflightRefusal) {
		// Managed hosts are still actionable. Retain the fixed preflight check
		// name for grouping, never the CLI's observed host or listener details.
		for _, check := range []string{
			"host-ports", "host-architecture", "cpu-baseline", "host-cpu", "host-memory",
			"host-storage", "host-swap", "cgroup-memory-controller", "clock-synchronized",
			"container-compose-plugin", "container-runtime", "kernel-namespaces",
		} {
			if strings.Contains(lower, check+":") {
				return stackKitHostPreflightRefusal + " (" + check + ")"
			}
		}
		return stackKitHostPreflightRefusal
	}
	value = secrets.Redact(strings.TrimSpace(value))
	value = sentryURLPattern.ReplaceAllString(value, "[url]")
	value = sentryEmailPattern.ReplaceAllString(value, "[email]")
	value = sentryIPv4Pattern.ReplaceAllString(value, "[ip]")
	if len(value) > maxSentryTextBytes {
		value = value[:maxSentryTextBytes] + "... [truncated]"
	}
	return value
}

func applyErrorDerivedCorrelation(scope *sentry.Scope, err error) {
	if scope == nil || err == nil {
		return
	}
	text := err.Error()
	var pe *ProvisionError
	if errors.As(err, &pe) {
		text = strings.TrimSpace(pe.Message + "\n" + pe.Details)
	}
	if user := extractSSHUser(text); user != "" {
		scope.SetTag(sshUserField, user)
	}
	if target := extractHealthTarget(text); target != "" {
		scope.SetTag(healthTargetField, target)
	}
}

func putCorrelationAlias(values map[string]interface{}, key string, candidates ...string) {
	if values == nil || strings.TrimSpace(key) == "" {
		return
	}
	if existing, ok := values[key]; ok && strings.TrimSpace(fmt.Sprintf("%v", existing)) != "" {
		return
	}
	if value := firstNonEmpty(candidates...); value != "" {
		values[key] = safeSentryText(value)
	}
}

func extractSSHUser(text string) string {
	match := sentrySSHUserPattern.FindStringSubmatch(text)
	if len(match) != 2 {
		return ""
	}
	return safeSentryText(match[1])
}

func extractHealthTarget(text string) string {
	match := sentryHealthTargetPattern.FindStringSubmatch(text)
	if len(match) != 2 {
		return ""
	}
	return safeSentryText(match[1])
}

func applyProviderErrorScope(scope *sentry.Scope, info providererrors.Info) {
	if scope == nil || !info.HasSignal() {
		return
	}
	if info.Provider != "" {
		scope.SetTag("provider_id", info.Provider)
	}
	if info.Code != "" {
		scope.SetTag("provider_error_code", info.Code)
	}
	if info.Category != "" {
		scope.SetTag("provider_error_category", info.Category)
	}
	if info.RetryHint != "" {
		scope.SetTag("provider_retry_hint", info.RetryHint)
	}
	scope.SetContext("provider_error", sentry.Context{
		"provider_id":          info.Provider,
		"provider_error_code":  info.Code,
		"category":             info.Category,
		"retry_hint":           info.RetryHint,
		"summary":              safeSentryText(info.Summary),
		"terminal_for_attempt": info.Terminal,
	})
}
