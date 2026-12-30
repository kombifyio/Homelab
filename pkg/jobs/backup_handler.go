package jobs

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// BackupNodeResolver returns the StackKits request that addresses the server a
// stack runs on: its agent, kit and applied StackSpec. It is resolved at
// dispatch rather than carried in the job, because a stack can be re-enrolled
// between the scan and the run and a stale agent id would send the backup to a
// worker that no longer owns the node.
type BackupNodeResolver func(ctx context.Context, tenantID, ownerID, stackID, nodeRef string) (StackKitLifecycleRequest, error)

// BackupAdmissionRequest is the immutable identity envelope resolved before a
// backup may be enqueued.
type BackupAdmissionRequest struct {
	TenantID string
	StackID  string
	// UserID is the subject the entitlement chain resolves. It is required:
	// an unattributed backup cannot be gated, and a gate that cannot identify
	// the subject must deny rather than guess.
	UserID string
	// NodeRef is the store's server within the stack: '' for its one server,
	// the kit node name (home-main, cloud-edge) beside it.
	NodeRef string
	// IncludeContent requests the content data classes on top of config.
	// Media classes ride the same flag today; splitting them is the per-class
	// retention work in kombify-StackKits-dwu2.
	IncludeContent bool
}

// BackupAdmissionDecision is the result of the pre-enqueue gate. A denied
// decision carries the structured envelope the surface renders; it is never a
// bare error, because the customer has to be told which tier they are on and
// what, if anything, they can do about it.
type BackupAdmissionDecision struct {
	Denied         bool
	IncludeContent bool
	// Details is the structured denial envelope, populated only when denied.
	Details map[string]any
}

// BackupAdmission resolves the backup entitlement for one stack.
// Implementations must be read-only and must fail closed: a missing checker or
// a check error denies. Uncapped plans remain retention-limited, while plans
// carrying a fixed remote-copy byte cap (D-2026-12-25-02: Pro 200 GB Beta /
// 500 GB regular) enforce that cap against control-plane measured usage.
//
// This runs BEFORE the job is enqueued, never inside the handler. Enqueuing
// first and checking later would already have committed the platform to the
// cost-bearing action the gate exists to refuse.
type BackupAdmission func(context.Context, BackupAdmissionRequest) (BackupAdmissionDecision, error)

// ErrBackupAdmissionUnavailable reports that no admission authority is wired.
// It is deliberately an error rather than an allow: an unconfigured gate must
// never read as an approved one.
var ErrBackupAdmissionUnavailable = fmt.Errorf("backup admission authority is not configured")

// AdmitBackup resolves the gate for one request. A nil admission denies.
func AdmitBackup(ctx context.Context, admission BackupAdmission, req BackupAdmissionRequest) (BackupAdmissionDecision, error) {
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.StackID = strings.TrimSpace(req.StackID)
	req.UserID = strings.TrimSpace(req.UserID)
	if req.TenantID == "" || req.StackID == "" || req.UserID == "" {
		return BackupAdmissionDecision{Denied: true}, fmt.Errorf("backup admission requires exact tenant, stack and subject identity")
	}
	if admission == nil {
		return BackupAdmissionDecision{Denied: true}, ErrBackupAdmissionUnavailable
	}
	decision, err := admission(ctx, req)
	if err != nil {
		// A failing authority denies. The alternative - treating an
		// unreachable gate as permission - is how a fail-closed contract
		// silently becomes fail-open under load.
		return BackupAdmissionDecision{Denied: true}, err
	}
	return decision, nil
}

// BackupPayload is the durable job payload. It carries identity only:
// repository credentials are resolved from encrypted custody at dispatch time
// and never persist in a job row, a log line or a result.
type BackupPayload struct {
	TenantID string `json:"tenant_id"`
	StackID  string `json:"stack_id"`
	// NodeRef is the store's server within the stack (see BackupAdmissionRequest).
	NodeRef        string `json:"node_ref,omitempty"`
	StackName      string `json:"stack_name,omitempty"`
	OwnerID        string `json:"owner_id,omitempty"`
	IncludeContent bool   `json:"include_content"`
}

// BackupHandler runs one admitted backup: it brings the store that comes with
// the plan to the server, has the server back up and copy there, and records
// what the copy came to.
//
// It does not re-run the entitlement gate. The scan resolved it before the job
// existed. The terms are read again only because the plan may have changed
// since, and the store must get the current ones.
//
// The setup of a home never waits for any of this. A store that cannot be
// reached, a server that is offline or a release that cannot copy yet leaves
// the local backup alone and is recorded. RecordRemoteCopy sets the next try.
func BackupHandler(cfg *ProvisionConfig) JobHandler {
	return func(ctx context.Context, job *Job, q *Queue) error {
		if cfg == nil {
			return fmt.Errorf("backup handler is not configured")
		}
		payload, err := backupPayloadFromJob(job)
		if err != nil {
			return err
		}
		if cfg.StackKitCommander == nil || cfg.BackupNodeResolver == nil || cfg.RemoteCopies == nil {
			return fmt.Errorf("no backup dispatcher is configured: the typed agent commander, node resolver and copy ledger are required")
		}
		return runRemoteCopy(ctx, cfg, job, payload)
	}
}

// processExitLine is the process error the Guard appends to stderr last
// ("exit status 1"); the cause is the line the CLI wrote before it.
var processExitLine = regexp.MustCompile(`^(?:exit status -?\d+|signal: [\w ]+)$`)

// backupFailureCause is the cause a failed node backup reported, recorded in
// the job error so an owner (and the backup read) can say why a backup fails:
// the typed StackKits reason code, otherwise the last line the node wrote to
// stderr, redacted and bounded. The Guard redacts stderr already; this
// redacts again so no stored job error can carry secret material.
func backupFailureCause(result *agentpb.StackKitResult) string {
	if result == nil {
		return ""
	}
	if failure := typedStackKitFailureFromResult(result); failure.ReasonCode != "" {
		return failure.ReasonCode
	}
	lines := strings.Split(strings.TrimSpace(result.Stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(secrets.Redact(lines[i])); line != "" && !processExitLine.MatchString(line) {
			if len(line) > 300 {
				line = strings.ToValidUTF8(line[:300], "")
			}
			return line
		}
	}
	return ""
}

// backupCommandTimeoutSeconds bounds one snapshot on the node. A first seed of
// a large library is slow, so this is generous; the queue, not the command,
// owns retry.
const backupCommandTimeoutSeconds = 3600

func backupPayloadFromJob(job *Job) (BackupPayload, error) {
	if job == nil {
		return BackupPayload{}, fmt.Errorf("backup job is required")
	}
	raw := job.Payload
	payload := BackupPayload{
		TenantID:  payloadString(raw, "tenant_id"),
		StackID:   payloadString(raw, "stack_id"),
		NodeRef:   payloadString(raw, "node_ref"),
		StackName: payloadString(raw, "stack_name"),
		OwnerID:   payloadString(raw, "owner_id"),
	}
	if payload.StackID == "" {
		payload.StackID = strings.TrimSpace(job.TargetID)
	}
	if payload.StackName == "" {
		payload.StackName = strings.TrimSpace(job.TargetName)
	}
	if payload.TenantID == "" || payload.StackID == "" {
		return BackupPayload{}, fmt.Errorf("backup job requires exact tenant and stack identity")
	}
	return payload, nil
}
