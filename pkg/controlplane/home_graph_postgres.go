package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// homeGraphRestoreItem mirrors one restore item; the caller validated its shape.
type homeGraphRestoreItem struct {
	Kind      string `json:"kind"`
	KombifyID string `json:"kombifyId"`
	Field     string `json:"field"`
}

const maxHomeGraphRestore = 256

const homeGraphColumns = `tenant_id, owner_subject_id, space_id, graph::text, graph_revision, restore::text, status,
	synced_revision, result::text, error_code, failure_count, synced_at, last_attempt_at, created_at, updated_at, remove_areas::text,
	installation, service_id, COALESCE(target_revision, 0), COALESCE(synced_service_id, ''), COALESCE(adoption_digest, '')`

var homeGraphInstallationPattern = regexp.MustCompile(`^home-assistant-[0-9a-f]{32}$`)
var homeGraphReceiptPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func homeGraphScope(tenantID, ownerSubjectID, spaceID string) (string, string, string, error) {
	tenantID, ownerSubjectID, spaceID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerSubjectID), strings.TrimSpace(spaceID)
	if tenantID == "" || ownerSubjectID == "" || spaceID == "" {
		return "", "", "", fmt.Errorf("controlplane: tenant, owner and space are required for a home graph")
	}
	return tenantID, ownerSubjectID, spaceID, nil
}

// ValidateHomeGraphTarget admits the empty target or a complete one. The
// columns carry no database constraint (an expand migration cannot add one to
// an existing table), so this is the check every write passes.
func ValidateHomeGraphTarget(target HomeGraphTarget) error {
	if target == (HomeGraphTarget{}) {
		return nil
	}
	if (target.AdoptionDigest != "" && !homeGraphReceiptPattern.MatchString(target.AdoptionDigest)) ||
		!homeGraphInstallationPattern.MatchString(target.Installation) || strings.TrimSpace(target.ServiceID) == "" ||
		len(target.ServiceID) > MaxHomeGraphServiceIDBytes || !utf8.ValidString(target.ServiceID) || strings.ContainsAny(target.ServiceID, "\x00\r\n") || strings.TrimSpace(target.ServiceID) != target.ServiceID {
		return fmt.Errorf("controlplane: home graph target needs a valid installation and service")
	}
	return nil
}

// requireHomeGraphTarget refuses the result of a run for another target than
// the stored one.
func requireHomeGraphTarget(current *HomeGraphState, target HomeGraphTarget, revision int64) error {
	if current.Target() != target || revision < current.TargetRevision || revision > current.GraphRevision || revision < current.SyncedRevision {
		return fmt.Errorf("%w: the home graph is bound to another Home Assistant installation", ErrConflict)
	}
	return nil
}

func scanHomeGraph(row rowScanner) (*HomeGraphState, error) {
	var (
		out                   HomeGraphState
		graph, restore        string
		removeAreaRefs        string
		result, errorCode     sql.NullString
		syncedAt, lastAttempt sql.NullTime
		installation, service sql.NullString
	)
	if err := row.Scan(&out.TenantID, &out.OwnerSubjectID, &out.SpaceID, &graph, &out.GraphRevision, &restore, &out.Status,
		&out.SyncedRevision, &result, &errorCode, &out.FailureCount, &syncedAt, &lastAttempt, &out.CreatedAt, &out.UpdatedAt, &removeAreaRefs,
		&installation, &service, &out.TargetRevision, &out.SyncedServiceID, &out.AdoptionDigest); err != nil {
		return nil, err
	}
	out.Graph, out.Restore = json.RawMessage(graph), json.RawMessage(restore)
	out.RemoveAreaRefs = json.RawMessage(removeAreaRefs)
	if result.Valid {
		out.Result = json.RawMessage(result.String)
	}
	out.ErrorCode = errorCode.String
	out.Installation, out.ServiceID = installation.String, service.String
	if syncedAt.Valid {
		t := syncedAt.Time.UTC()
		out.SyncedAt = &t
	}
	if lastAttempt.Valid {
		t := lastAttempt.Time.UTC()
		out.LastAttemptAt = &t
	}
	return &out, nil
}

func decodeHomeGraphRestore(raw json.RawMessage) ([]homeGraphRestoreItem, error) {
	items := []homeGraphRestoreItem{}
	if len(raw) == 0 {
		return items, nil
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("controlplane: home graph restore list is not an array: %w", err)
	}
	return items, nil
}

func encodeHomeGraphRestore(items []homeGraphRestoreItem) string {
	if items == nil {
		items = []homeGraphRestoreItem{}
	}
	raw, _ := json.Marshal(items)
	return string(raw)
}

func decodeHomeGraphAreas(raw json.RawMessage) ([]string, error) {
	ids := []string{}
	if len(raw) == 0 {
		return ids, nil
	}
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, fmt.Errorf("controlplane: home graph removal list is not an array: %w", err)
	}
	return ids, nil
}

func encodeHomeGraphAreas(ids []string) string {
	if ids == nil {
		ids = []string{}
	}
	raw, _ := json.Marshal(ids)
	return string(raw)
}

// mergeHomeGraphAreas combines choices from the same observation.
func mergeHomeGraphAreas(waiting, incoming []string) []string {
	var out []string
	for _, id := range append(append([]string{}, waiting...), incoming...) {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) > maxHomeGraphRestore {
		out = out[len(out)-maxHomeGraphRestore:]
	}
	return out
}

// withoutHomeGraphAreas is the set of waiting references that were not sent.
func withoutHomeGraphAreas(waiting, sent []string) []string {
	return slices.DeleteFunc(slices.Clone(waiting), func(id string) bool { return slices.Contains(sent, id) })
}

// homeGraphPut is one decoded PutHomeGraph request.
type homeGraphPut struct {
	tenantID, ownerSubjectID, spaceID string
	graph                             json.RawMessage
	revision                          int64
	restore                           []homeGraphRestoreItem
	removeAreaRefs                    []string
	target                            HomeGraphTarget
}

func (p homeGraphPut) hasActions() bool { return len(p.restore) > 0 || len(p.removeAreaRefs) > 0 }

func (s *PostgresStore) PutHomeGraph(ctx context.Context, tenantID, ownerSubjectID, spaceID string, graph json.RawMessage, revision int64, restore, removeAreaRefs json.RawMessage, target HomeGraphTarget) (*HomeGraphState, HomeGraphPutOutcome, error) {
	if s == nil || s.db == nil {
		return nil, "", fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerSubjectID, spaceID, err := homeGraphScope(tenantID, ownerSubjectID, spaceID)
	if err != nil {
		return nil, "", err
	}
	if len(graph) == 0 || len(graph) > MaxHomeGraphBytes || revision < 0 {
		return nil, "", fmt.Errorf("controlplane: home graph is empty, too large or has no revision")
	}
	if err = ValidateHomeGraphTarget(target); err != nil {
		return nil, "", err
	}
	put := homeGraphPut{tenantID: tenantID, ownerSubjectID: ownerSubjectID, spaceID: spaceID, graph: graph, revision: revision, target: target}
	if put.restore, err = decodeHomeGraphRestore(restore); err != nil {
		return nil, "", err
	}
	if put.removeAreaRefs, err = decodeHomeGraphAreas(removeAreaRefs); err != nil {
		return nil, "", err
	}
	if err = stackkitcommand.ValidateHomeGraphRemoveAreaRefs(put.removeAreaRefs); err != nil {
		return nil, "", err
	}
	var (
		out     *HomeGraphState
		outcome HomeGraphPutOutcome
	)
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		current, created, err := put.lock(ctx, tx)
		if err != nil {
			return err
		}
		if created {
			out, outcome = current, HomeGraphPutChanged
			return nil
		}
		out, outcome, err = put.merge(ctx, tx, current)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return out, outcome, nil
}

// lock returns the locked row, after creating it when the space has none. A
// request with actions never creates one: they need an already stored target.
func (p homeGraphPut) lock(ctx context.Context, tx *sql.Tx) (*HomeGraphState, bool, error) {
	created := false
	if !p.hasActions() {
		// Concurrent first writes for a new space: the loser of the insert
		// race waits on the winner's row, does nothing and then locks and
		// merges into it like any later write.
		inserted, err := tx.ExecContext(ctx, `INSERT INTO home_graph_state
				(tenant_id, owner_subject_id, space_id, graph, graph_revision, status, installation, service_id, target_revision, adoption_digest)
			VALUES ($1, $2, $3, $4::jsonb, $5, 'pending', NULLIF($6::text, ''), NULLIF($7::text, ''), CASE WHEN $6::text <> '' THEN $5::bigint END, NULLIF($8::text, ''))
			ON CONFLICT (tenant_id, owner_subject_id, space_id) DO NOTHING`,
			p.tenantID, p.ownerSubjectID, p.spaceID, string(p.graph), p.revision, p.target.Installation, p.target.ServiceID, p.target.AdoptionDigest)
		if err != nil {
			return nil, false, err
		}
		rows, _ := inserted.RowsAffected()
		created = rows == 1
	}
	current, err := scanHomeGraph(tx.QueryRowContext(ctx, `SELECT `+homeGraphColumns+`
		FROM home_graph_state WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3 FOR UPDATE`,
		p.tenantID, p.ownerSubjectID, p.spaceID))
	if errors.Is(err, sql.ErrNoRows) && p.hasActions() {
		return nil, false, fmt.Errorf("%w: no home graph is stored for the requested actions", ErrConflict)
	}
	return current, created, err
}

// admit checks the request against the locked row's target and revision and
// reports whether it moves the graph to another target.
func (p homeGraphPut) admit(current *HomeGraphState) (rebind bool, err error) {
	unbound, sameTarget := p.target == (HomeGraphTarget{}), p.target == current.Target()
	if p.hasActions() && (unbound || !sameTarget || p.revision != current.GraphRevision) {
		return false, fmt.Errorf("%w: home graph actions need the stored installation and revision", ErrConflict)
	}
	if unbound && !sameTarget && p.revision >= current.GraphRevision {
		return false, fmt.Errorf("%w: a bound graph cannot accept unscoped references", ErrConflict)
	}
	if sameTarget || p.revision < current.GraphRevision {
		return false, nil
	}
	if p.revision == current.GraphRevision {
		return false, fmt.Errorf("%w: only a higher home graph revision changes the installation", ErrConflict)
	}
	return true, nil
}

// merge applies the request to the locked row.
func (p homeGraphPut) merge(ctx context.Context, tx *sql.Tx, current *HomeGraphState) (*HomeGraphState, HomeGraphPutOutcome, error) {
	rebind, err := p.admit(current)
	if err != nil {
		return nil, "", err
	}
	if p.revision < current.GraphRevision {
		return current, HomeGraphPutStale, nil
	}
	target := current.Target()
	var waiting []homeGraphRestoreItem
	var waitingAreas []string
	if rebind {
		// What waited was meant for the former installation.
		target = p.target
	} else {
		if waiting, err = decodeHomeGraphRestore(current.Restore); err != nil {
			return nil, "", err
		}
		// A later graph can change what an empty area means even on the
		// same installation. Only restore decisions follow such an edit.
		if p.revision == current.GraphRevision {
			if waitingAreas, err = decodeHomeGraphAreas(current.RemoveAreaRefs); err != nil {
				return nil, "", err
			}
		}
	}
	added := len(withoutHomeGraphAreas(p.removeAreaRefs, waitingAreas)) > 0
	if added && (current.Status != HomeGraphStatusSynced || !current.OffersAreaRemoval(p.removeAreaRefs, time.Now())) {
		return nil, "", fmt.Errorf("%w: home graph area choices need the current report", ErrConflict)
	}
	for _, item := range p.restore {
		added = added || !slices.Contains(waiting, item)
	}
	if p.revision == current.GraphRevision && !added {
		return current, HomeGraphPutUnchanged, nil
	}
	// An equal revision keeps the stored graph; only a higher one replaces it.
	newGraph := string(current.Graph)
	if p.revision > current.GraphRevision {
		newGraph = string(p.graph)
	}
	out, err := scanHomeGraph(tx.QueryRowContext(ctx, `UPDATE home_graph_state SET
			graph = $4::jsonb, graph_revision = $5, restore = $6::jsonb, status = 'pending',
			error_code = NULL, failure_count = 0, updated_at = now(), remove_areas = $7::jsonb,
			installation = NULLIF($8::text, ''), service_id = NULLIF($9::text, ''), adoption_digest = NULLIF($11::text, ''),
			target_revision = CASE WHEN $10::boolean THEN $5::bigint ELSE target_revision END,
			synced_service_id = CASE WHEN $10::boolean THEN NULL ELSE synced_service_id END,
			result = CASE WHEN $10::boolean THEN NULL ELSE result END,
			synced_revision = CASE WHEN $10::boolean THEN -1 ELSE synced_revision END,
			synced_at = CASE WHEN $10::boolean THEN NULL ELSE synced_at END,
			last_attempt_at = CASE WHEN $10::boolean THEN NULL ELSE last_attempt_at END
		WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3 RETURNING `+homeGraphColumns,
		p.tenantID, p.ownerSubjectID, p.spaceID, newGraph, p.revision, encodeHomeGraphRestore(dedupeHomeGraphRestore(waiting, p.restore)),
		encodeHomeGraphAreas(mergeHomeGraphAreas(waitingAreas, p.removeAreaRefs)), target.Installation, target.ServiceID, rebind, target.AdoptionDigest))
	if err != nil {
		return nil, "", err
	}
	return out, HomeGraphPutChanged, nil
}

// RecentAreaReport checks the node's observation and the independent
// database receipt. Delayed results never restart the consent window.
func (s *HomeGraphState) RecentAreaReport(observedAt, now time.Time) bool {
	const lifetime = 45 * time.Minute
	return s.SyncedAt != nil && !now.Before(*s.SyncedAt) && now.Sub(*s.SyncedAt) < lifetime &&
		!now.Before(observedAt) && now.Sub(observedAt) < lifetime
}

// OffersAreaRemoval checks the exact report under the enqueue lock and
// again at dispatch. A refresh can replace it at the same revision.
func (s *HomeGraphState) OffersAreaRemoval(refs []string, now time.Time) bool {
	if len(refs) == 0 || stackkitcommand.ValidateHomeGraphRemoveAreaRefs(refs) != nil || s.SyncedRevision != s.GraphRevision ||
		s.SyncedServiceID == "" || s.ServiceID != s.SyncedServiceID || s.Installation == "" {
		return false
	}
	header, err := stackkitcommand.DecodeHomeGraphDocument(s.Graph)
	if err != nil || header.SpaceID != s.SpaceID || header.Revision != s.GraphRevision || header.LeadingSystem != "kombify" {
		return false
	}
	var result stackkitcommand.HomeGraphSyncResult
	if json.Unmarshal(s.Result, &result) != nil || result.Validate() != nil ||
		result.Revision != s.GraphRevision || result.LeadingSystem != "kombify" || !s.RecentAreaReport(result.SyncedAt, now) ||
		string(result.Inventory.Installation) != s.Installation {
		return false
	}
	offers := make(map[string]bool, len(result.UnusedAreas))
	for _, area := range result.UnusedAreas {
		offers[area.RemovalRef] = true
	}
	for _, ref := range refs {
		if !offers[ref] {
			return false
		}
	}
	return true
}

// dedupeHomeGraphRestore merges the incoming items after the waiting ones,
// dedupes them and drops the oldest beyond the cap.
func dedupeHomeGraphRestore(waiting, incoming []homeGraphRestoreItem) []homeGraphRestoreItem {
	seen := map[homeGraphRestoreItem]bool{}
	var out []homeGraphRestoreItem
	for _, list := range [][]homeGraphRestoreItem{waiting, incoming} {
		for _, item := range list {
			if seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	if len(out) > maxHomeGraphRestore {
		out = out[len(out)-maxHomeGraphRestore:]
	}
	return out
}

func (s *PostgresStore) GetHomeGraph(ctx context.Context, tenantID, ownerSubjectID, spaceID string) (*HomeGraphState, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerSubjectID, spaceID, err := homeGraphScope(tenantID, ownerSubjectID, spaceID)
	if err != nil {
		return nil, err
	}
	var out *HomeGraphState
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		row, err := scanHomeGraph(tx.QueryRowContext(ctx, `SELECT `+homeGraphColumns+`
			FROM home_graph_state WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3`,
			tenantID, ownerSubjectID, spaceID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		out = row
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) ListHomeGraphs(ctx context.Context, tenantID, ownerSubjectID string) ([]HomeGraphState, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerSubjectID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerSubjectID)
	if tenantID == "" || ownerSubjectID == "" {
		return nil, fmt.Errorf("controlplane: tenant and owner are required for home graphs")
	}
	var out []HomeGraphState
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+homeGraphColumns+`
			FROM home_graph_state WHERE tenant_id = $1 AND owner_subject_id = $2 ORDER BY space_id LIMIT 64`,
			tenantID, ownerSubjectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := scanHomeGraph(rows)
			if err != nil {
				return err
			}
			out = append(out, *row)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PostgresStore) MarkHomeGraphAttempt(ctx context.Context, tenantID, ownerSubjectID, spaceID string, revision int64, target HomeGraphTarget) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerSubjectID, spaceID, err := homeGraphScope(tenantID, ownerSubjectID, spaceID)
	if err != nil {
		return err
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE home_graph_state SET last_attempt_at = now()
			WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3 AND graph_revision = $4
			AND installation IS NOT DISTINCT FROM NULLIF($5::text, '')
			AND service_id IS NOT DISTINCT FROM NULLIF($6::text, '')
			AND adoption_digest IS NOT DISTINCT FROM NULLIF($7::text, '')`, tenantID, ownerSubjectID, spaceID, revision, target.Installation, target.ServiceID, target.AdoptionDigest)
		return err
	})
}

func (s *PostgresStore) CompleteHomeGraphSync(ctx context.Context, tenantID, ownerSubjectID, spaceID string, revision int64, sentRestore, sentRemoveAreaRefs, result json.RawMessage, executedBy string, target HomeGraphTarget) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerSubjectID, spaceID, err := homeGraphScope(tenantID, ownerSubjectID, spaceID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(executedBy) == "" || len(executedBy) > MaxHomeGraphServiceIDBytes ||
		(target.ServiceID != "" && target.ServiceID != executedBy) {
		return fmt.Errorf("%w: another service answered the sync", ErrConflict)
	}
	if len(result) == 0 || len(result) > MaxHomeGraphBytes {
		return fmt.Errorf("controlplane: home graph result is empty or too large")
	}
	if err = ValidateHomeGraphTarget(target); err != nil {
		return err
	}
	sent, err := decodeHomeGraphRestore(sentRestore)
	if err != nil {
		return err
	}
	sentAreas, err := decodeHomeGraphAreas(sentRemoveAreaRefs)
	if err != nil {
		return err
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		current, err := scanHomeGraph(tx.QueryRowContext(ctx, `SELECT `+homeGraphColumns+`
			FROM home_graph_state WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3 FOR UPDATE`,
			tenantID, ownerSubjectID, spaceID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err = requireHomeGraphTarget(current, target, revision); err != nil {
			return err
		}
		waiting, err := decodeHomeGraphRestore(current.Restore)
		if err != nil {
			return err
		}
		sentSet := map[homeGraphRestoreItem]bool{}
		for _, item := range sent {
			sentSet[item] = true
		}
		remaining := make([]homeGraphRestoreItem, 0, len(waiting))
		for _, item := range waiting {
			if !sentSet[item] {
				remaining = append(remaining, item)
			}
		}
		waitingAreas, err := decodeHomeGraphAreas(current.RemoveAreaRefs)
		if err != nil {
			return err
		}
		remainingAreas := withoutHomeGraphAreas(waitingAreas, sentAreas)
		syncedRevision := revision
		if current.SyncedRevision > syncedRevision {
			syncedRevision = current.SyncedRevision
		}
		status := HomeGraphStatusSynced
		if current.GraphRevision > syncedRevision || len(remaining) > 0 || len(remainingAreas) > 0 {
			status = HomeGraphStatusPending
		}
		_, err = tx.ExecContext(ctx, `UPDATE home_graph_state SET
				status = $4, synced_revision = $5, restore = $6::jsonb, result = $7::jsonb, error_code = NULL, failure_count = 0,
				synced_at = now(), last_attempt_at = now(), updated_at = now(), remove_areas = $8::jsonb, synced_service_id = $9
			WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3`,
			tenantID, ownerSubjectID, spaceID, status, syncedRevision, encodeHomeGraphRestore(remaining), string(result), encodeHomeGraphAreas(remainingAreas), executedBy)
		return err
	})
}

func (s *PostgresStore) FailHomeGraphSync(ctx context.Context, tenantID, ownerSubjectID, spaceID string, revision int64, sentRestore, sentRemoveAreaRefs json.RawMessage, errorCode string, target HomeGraphTarget) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerSubjectID, spaceID, err := homeGraphScope(tenantID, ownerSubjectID, spaceID)
	if err != nil {
		return err
	}
	if err = ValidateHomeGraphTarget(target); err != nil {
		return err
	}
	sent, err := decodeHomeGraphRestore(sentRestore)
	if err != nil {
		return err
	}
	sentAreas, err := decodeHomeGraphAreas(sentRemoveAreaRefs)
	if err != nil {
		return err
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		current, err := scanHomeGraph(tx.QueryRowContext(ctx, `SELECT `+homeGraphColumns+`
			FROM home_graph_state WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3 FOR UPDATE`,
			tenantID, ownerSubjectID, spaceID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err = requireHomeGraphTarget(current, target, revision); err != nil {
			return err
		}
		waiting, err := decodeHomeGraphRestore(current.Restore)
		if err != nil {
			return err
		}
		sentSet := map[homeGraphRestoreItem]bool{}
		for _, item := range sent {
			sentSet[item] = true
		}
		superseded := current.GraphRevision > revision
		for _, item := range waiting {
			superseded = superseded || !sentSet[item]
		}
		waitingAreas, err := decodeHomeGraphAreas(current.RemoveAreaRefs)
		if err != nil {
			return err
		}
		remaining := withoutHomeGraphAreas(waitingAreas, sentAreas)
		superseded = superseded || len(remaining) > 0
		// Only a pending native backup resumes the same operation. On
		// other failures require a new report and explicit selection.
		if errorCode == HomeGraphBackupPendingCode && !superseded {
			remaining = waitingAreas
		}
		if superseded {
			// A newer revision or a newly added restore waits: the failure
			// belongs to a superseded request and must not hide it.
			_, err = tx.ExecContext(ctx, `UPDATE home_graph_state SET last_attempt_at = now(), remove_areas = $4::jsonb
				WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3`, tenantID, ownerSubjectID, spaceID, encodeHomeGraphAreas(remaining))
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE home_graph_state SET status = 'failed', error_code = $4, remove_areas = $5::jsonb,
				failure_count = LEAST(failure_count, 1000) + 1, last_attempt_at = now(), updated_at = now()
			WHERE tenant_id = $1 AND owner_subject_id = $2 AND space_id = $3`, tenantID, ownerSubjectID, spaceID, errorCode, encodeHomeGraphAreas(remaining))
		return err
	})
}

// HomeGraphRetryDelay is the wait after the given number of consecutive
// failures: base, doubling per failure, capped at HomeGraphRetryMax.
func HomeGraphRetryDelay(base time.Duration, failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	delay := base
	for i := 1; i < failures && delay < HomeGraphRetryMax; i++ {
		delay *= 2
	}
	if delay > HomeGraphRetryMax {
		delay = HomeGraphRetryMax
	}
	return delay
}

// HomeGraphRetryDue reports whether a stored state needs a sync run now, per
// the scheduling rules: a pending revision or restore, a failed run retried
// after retryAfter doubling per consecutive failure up to HomeGraphRetryMax
// (except invalid requests and unverified backups), and a synced state older than driftEvery.
// Check for a restored installation or an upgraded node at least as often
// as a healthy home, using the existing reconciliation pass.
func HomeGraphRetryDue(state HomeGraphState, now time.Time, retryAfter, driftEvery time.Duration) bool {
	if state.LastAttemptAt != nil && now.Sub(*state.LastAttemptAt) < time.Minute {
		return false
	}
	switch state.Status {
	case HomeGraphStatusPending:
		return true
	case HomeGraphStatusFailed:
		if state.ErrorCode == HomeGraphRequestInvalidCode || state.ErrorCode == HomeGraphBackupFailedCode {
			return false
		}
		delay := HomeGraphRetryDelay(retryAfter, state.FailureCount)
		switch state.ErrorCode {
		case HomeGraphBackupPendingCode, "home_graph_installation_unproven", "home_graph_installation_changed", "home_graph_adoption_pending":
			if driftEvery > 0 {
				delay = min(delay, driftEvery)
			}
		}
		return state.LastAttemptAt == nil || now.Sub(*state.LastAttemptAt) >= delay
	case HomeGraphStatusSynced:
		return state.SyncedAt == nil || now.Sub(*state.SyncedAt) >= driftEvery
	}
	return false
}

var _ HomeGraphStore = (*PostgresStore)(nil)
