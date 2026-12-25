package controlplane

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// LockInstalledApplicationTx is the first installation lock for both reservation
// and dispatch. A busy inventory writer or inspector takes priority over an
// automatic proposal. The transaction holds the same applied row a report
// replaces, before locking worker, service and trust rows.
func (s *PostgresStore) LockInstalledApplicationTx(ctx context.Context, tx *sql.Tx, tenant, stack, server string) error {
	if err := s.LockUpdateGroupReadTx(ctx, tx, tenant); err != nil {
		return noInspection(err)
	}
	var node string
	return tx.QueryRowContext(ctx, `
 SELECT a.node_ref FROM stack_applied_states a
 WHERE a.tenant_id=$1 AND a.stack_id=$2 AND a.server_id=$3 AND a.status='verified'
 AND NOT EXISTS (SELECT 1 FROM stack_applied_states other
  WHERE other.tenant_id=a.tenant_id AND other.stack_id=a.stack_id AND other.server_id=a.server_id
  AND other.status='verified' AND other.node_ref<>a.node_ref)
 FOR UPDATE OF a SKIP LOCKED`, tenant, stack, server).Scan(&node)
}

// A missing local observation is a normal negative decision. Preserve actual
// SQL errors so an unavailable database cannot be mistaken for an owner veto.
func noInspection(err error) error {
	if errors.Is(err, ErrInspectionMismatch) {
		return sql.ErrNoRows
	}
	return err
}

// The local contract carries the same versioned inspection the node produced,
// with the Hub's lifetime and a stable binding for the reservation. It is
// produced under locks, never accepted from a request, job or event body.
type installedUpdateEvidence struct {
	Inspection     *stackkitcommand.UpdateInspection `json:"inspection"`
	GuardVersion   string                            `json:"guard_version"`
	Binding        string                            `json:"binding"`
	ValidUntil     time.Time                         `json:"valid_until"`
	HeartbeatUntil time.Time                         `json:"heartbeat_until"`
}

func (s *PostgresStore) InstalledApplicationEvidenceTx(ctx context.Context, tx *sql.Tx, tenant, stack, server, agent, service, key string) (json.RawMessage, error) {
	if s == nil || tx == nil || tenant == "" || stack == "" || server == "" || agent == "" || service == "" || key == "" {
		return nil, sql.ErrNoRows
	}
	x, err := lockCurrentInspectionWorkspace(ctx, tx, tenant, agent, server)
	if err != nil {
		return nil, noInspection(err)
	}
	if x.stack != stack {
		return nil, sql.ErrNoRows
	}

	// The signed CLI resolves the service key. Do not equate the service,
	// workload, module and use-case names or select the first of several matches.
	var workload string
	for ref, attempt := range x.reads.Latest {
		if attempt.Service != service || attempt.Scope != x.scope {
			continue
		}
		if ref == "" || workload != "" {
			return nil, sql.ErrNoRows
		}
		workload = ref
	}
	if workload == "" {
		return nil, sql.ErrNoRows
	}
	d, err := x.currentInspection(ctx, tx, tenant, server, service, workload)
	if err != nil {
		return nil, noInspection(err)
	}
	if d.ServiceKey != key || d.Intent != "running" || d.IntentRevision == 0 || d.IntentDigest == "" || d.Health != "healthy" {
		return nil, sql.ErrNoRows
	}
	seen := workloadUseCaseCounts(x.workloads)
	matches := 0
	for _, w := range x.workloads {
		if w.WorkloadRef != workload {
			continue
		}
		slug, ok := inspectionTargetSlug(w, seen[w.UseCase], x.source.Release.GetVersion())
		if !ok || slug != d.UseCase || w.ModuleRefs[0] != d.Module {
			return nil, sql.ErrNoRows
		}
		matches++
	}
	if matches != 1 {
		return nil, sql.ErrNoRows
	}
	if err = checkUpdateGroupTx(ctx, tx, tenant, stack, server, service, key); err != nil {
		return nil, noInspection(err)
	}
	// Never allow a later intent, replacement installation or regenerated
	// enrollment to inherit a pending claim for the same version. The time
	// of a repeat observation is deliberately excluded from this identity.
	binding, err := json.Marshal([]any{"homelab.installed-application/v1", x.scope, service, x.reads.Latest[workload].Revision,
		d.StackID, d.NodeRef, d.Module, d.WorkloadRef, d.SpecHash, d.ApplyHash, d.PlanHash, d.IntentRevision, d.IntentDigest, d.Image, d.ImageDigest, d.PlatformDigest})
	if err != nil {
		return nil, err
	}
	return json.Marshal(installedUpdateEvidence{Inspection: d, GuardVersion: x.runtime.guard, Binding: fmt.Sprintf("sha256:%x", sha256.Sum256(binding)), ValidUntil: d.ObservedAt.Add(inspectionMaxAge), HeartbeatUntil: x.runtime.validUntil})
}
