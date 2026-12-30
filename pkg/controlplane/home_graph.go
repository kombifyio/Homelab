package controlplane

import (
	"context"
	"encoding/json"
	"time"
)

// Home graph sync states (HOME-GRAPH-TARGET.md, D-2026-11-09-03).
const (
	HomeGraphStatusPending = "pending"
	HomeGraphStatusSynced  = "synced"
	HomeGraphStatusFailed  = "failed"
)

// MaxHomeGraphBytes bounds the stored graph document.
const MaxHomeGraphBytes = 512 << 10

// HomeGraphState is the latest kombify home graph of one owner and space and
// the state of its sync to the owner's Home Assistant. Graph, Restore and
// RemoveAreaRefs are JSON documents the caller validated; Result is the validated
// stackkit.home-graph-sync-result/v1 of the last successful run. The Home
// Assistant credential is never part of it.
type HomeGraphState struct {
	TenantID       string
	OwnerSubjectID string
	SpaceID        string
	// Installation and ServiceID are the stored target; both empty when the
	// graph is not bound to a proven Home Assistant installation.
	Installation    string
	ServiceID       string
	AdoptionDigest  string
	TargetRevision  int64
	SyncedServiceID string
	Graph           json.RawMessage
	GraphRevision   int64
	// Restore is a JSON array of the drift items the owner chose to resolve
	// with the kombify value; kept until one sync ran with them.
	Restore json.RawMessage
	// RemoveAreaRefs holds the node-issued references selected in one report.
	// Only the matching revision and installation can use them.
	RemoveAreaRefs json.RawMessage
	Status         string
	SyncedRevision int64 // -1 until a sync succeeded
	Result         json.RawMessage
	ErrorCode      string
	FailureCount   int // consecutive failed runs; reset by a new revision, restore or success
	SyncedAt       *time.Time
	LastAttemptAt  *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// MaxHomeGraphServiceIDBytes bounds the service id of a target.
const MaxHomeGraphServiceIDBytes = 256

// HomeGraphTarget names the Home Assistant installation a home graph is synced
// to and the Homelab service that runs it. The zero value is the unbound, plain
// projection; every other target needs both fields.
type HomeGraphTarget struct {
	// A second approval on the same host is a different target generation.
	AdoptionDigest string
	Installation   string // home-assistant-<32 lower-case hex digits>
	ServiceID      string // opaque, compared exactly
}

// Target is the stored target of the state.
func (s HomeGraphState) Target() HomeGraphTarget {
	return HomeGraphTarget{Installation: s.Installation, ServiceID: s.ServiceID, AdoptionDigest: s.AdoptionDigest}
}

// HomeGraphPutOutcome is what PutHomeGraph did.
type HomeGraphPutOutcome string

const (
	// HomeGraphPutChanged: a higher revision replaced the graph, or restore
	// items or areas to remove were added.
	HomeGraphPutChanged HomeGraphPutOutcome = "changed"
	// HomeGraphPutUnchanged: the same revision again with nothing new.
	HomeGraphPutUnchanged HomeGraphPutOutcome = "unchanged"
	// HomeGraphPutStale: a lower revision than the stored one, ignored.
	HomeGraphPutStale HomeGraphPutOutcome = "stale"
)

// HomeGraphStore keeps the latest graph per tenant, owner and space.
type HomeGraphStore interface {
	// PutHomeGraph stores the graph when its revision is not lower than the
	// stored one and merges the restore items and area references (JSON
	// arrays). A lower revision changes nothing and returns the stored state.
	// The state is pending when the revision is unsynced or either list waits.
	//
	// Restore items merge into the pending set by kind, id and field
	// (newest 256 kept). Area references require the current report
	// and expire on a revision change. An empty list clears neither
	// at the same revision. The outcome says whether a sync run is due.
	//
	// Only a higher revision without actions binds the graph to a target or
	// changes the target; that drops both lists and the result, synced revision
	// and times of the former one. A bound graph refuses an empty target.
	// A restore item or area removal needs the stored
	// target and the stored revision. A request that breaks one of these rules
	// returns ErrConflict and leaves the row unchanged; a lower revision without
	// actions stays stale whatever its target.
	PutHomeGraph(ctx context.Context, tenantID, ownerSubjectID, spaceID string, graph json.RawMessage, revision int64, restore, removeAreaRefs json.RawMessage, target HomeGraphTarget) (*HomeGraphState, HomeGraphPutOutcome, error)
	// GetHomeGraph returns ErrNotFound when the owner stored no graph for the space.
	GetHomeGraph(ctx context.Context, tenantID, ownerSubjectID, spaceID string) (*HomeGraphState, error)
	ListHomeGraphs(ctx context.Context, tenantID, ownerSubjectID string) ([]HomeGraphState, error)
	// MarkHomeGraphAttempt records that a sync run was enqueued.
	MarkHomeGraphAttempt(ctx context.Context, tenantID, ownerSubjectID, spaceID string, revision int64, target HomeGraphTarget) error
	// CompleteHomeGraphSync stores the validated result of a run that synced
	// revision with the sent restore items and references, and removes exactly
	// those from the waiting lists. target is the one the run was sent to; when
	// the stored target differs it returns ErrConflict and changes nothing.
	CompleteHomeGraphSync(ctx context.Context, tenantID, ownerSubjectID, spaceID string, revision int64, sentRestore, sentRemoveAreaRefs, result json.RawMessage, executedBy string, target HomeGraphTarget) error
	// FailHomeGraphSync records a failed run of revision with the sent restore
	// items and keeps the restore list. Only a pending native backup
	// can resume the same area choices. A newer pending revision or
	// additional items keep the state pending.
	// A run for another target than the stored one returns ErrConflict and
	// changes nothing, not even the attempt time.
	FailHomeGraphSync(ctx context.Context, tenantID, ownerSubjectID, spaceID string, revision int64, sentRestore, sentRemoveAreaRefs json.RawMessage, errorCode string, target HomeGraphTarget) error
}

// HomeGraphRequestInvalidCode is the failure code of a request the node
// refused as malformed; it is not retried until a new revision or restore.
const HomeGraphRequestInvalidCode = "home_graph_request_invalid"

// A pending operation can resume. A damaged or unproven archive must
// never authorize changes or trigger more backups on a timer.
const (
	HomeGraphBackupFailedCode  = "home_graph_backup_failed"
	HomeGraphBackupPendingCode = "home_graph_backup_pending"
)

// HomeGraphRetryMax caps the retry backoff of a failing sync.
const HomeGraphRetryMax = 6 * time.Hour
