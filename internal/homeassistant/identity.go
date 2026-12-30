package homeassistant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var installationID = regexp.MustCompile(`^home-assistant-[0-9a-f]{32}$`)

var (
	// ErrInstallationUnproven: Home Assistant did not name its installation, or
	// the current active inventory has no single valid installation to compare it with.
	ErrInstallationUnproven = errors.New("the installation of this Home Assistant is not proven")
	// ErrInstallationChanged: another installation answers than the active one known to this homelab.
	ErrInstallationChanged = errors.New("another Home Assistant installation answers")
)

// InstallationID asks the StackKits integration which installation answers. It is a
// digest of the random instance ID Home Assistant gives itself once and keeps when it is
// renamed, never the name of the home. It is "" without that integration, without an
// administrator's token or without a valid instance ID.
//
// Nothing else stands in for it: a name or an address can repeat, and an account can be in
// a copy that has become another home. An exact copy still carries the same ID.
func (c *Client) InstallationID(ctx context.Context) (string, error) {
	var named struct {
		Installation string `json:"installation"`
	}
	if err := c.websocket(ctx, map[string]any{"type": "stackkits/installation"}, &named); err != nil && !errors.Is(err, errCoreCommandRefused) {
		return "", err
	}
	if !installationID.MatchString(named.Installation) {
		return "", nil
	}
	return named.Installation, nil
}

// requireKnownInstallation requires at least one valid installation identifier
// and requires every supplied identifier to agree on the exact same installation.
func requireKnownInstallation(known ...string) (string, error) {
	if len(known) == 0 {
		return "", ErrInstallationUnproven
	}
	expected := ""
	for _, one := range known {
		if !installationID.MatchString(one) {
			return "", ErrInstallationUnproven
		}
		if expected == "" {
			expected = one
		} else if expected != one {
			return "", ErrInstallationChanged
		}
	}
	return expected, nil
}

// proveInstallation requires at least one valid expected installation identifier
// (never probing with a stored token when no known installation is established),
// asks the answering Home Assistant for its installation ID, and fails closed on
// absence or mismatch.
func (c *Client) proveInstallation(ctx context.Context, known ...string) (string, error) {
	expected, err := requireKnownInstallation(known...)
	if err != nil {
		return "", err
	}
	if c == nil {
		return "", ErrUnauthorized
	}
	named, err := c.InstallationID(ctx)
	if err != nil {
		return "", err
	}
	if named == "" {
		return "", ErrInstallationUnproven
	}
	if named != expected {
		return "", ErrInstallationChanged
	}
	return named, nil
}

// requiresObservedInstallation reports whether this binding must prove its
// Home Assistant installation against current active inventory before use.
// Only fresh managed bootstrap (origin="new", management_scope="managed") has
// no prior known installation in inventory; native guest verification binds it.
func (b *InstanceBinding) requiresObservedInstallation() bool {
	return b != nil && !(b.Origin == instanceOriginNew && b.ManagementScope == managementScopeManaged)
}

func (b *InstanceBinding) verifyInstallation(ctx context.Context) (string, error) {
	if b == nil {
		return "", ErrUnauthorized
	}
	if !b.requiresObservedInstallation() {
		return "", nil
	}
	if b.verifyInstallationFn == nil {
		return "", ErrInstallationUnproven
	}
	return b.verifyInstallationFn(ctx)
}

type inventoryInstallationScope struct {
	TenantID       string
	OwnerID        string
	StackID        string
	RuntimeAgentID string
	ServerID       string
	ServiceID      string
	ContainerID    string
	InstanceRef    string
	// Only the identity already proved on a retained enrollment may
	// disambiguate installations. A requested target is not such proof.
	InstallationIdentity string
	Inconsistent         bool
}

type activeInventoryRow struct {
	NodeID              string
	ManualLink          bool
	PassiveGuard        bool
	ServiceID           string
	ServiceKey          string
	ContainerID         string
	HasConsent          bool
	ConsentContainer    string
	ConsentID           string
	HasAdoption         bool
	AdoptionContainer   string
	AdoptionHasInstance bool
	AdoptionID          string
	AdoptionProfile     string
	LinkedID            string
	HasHALink           bool
	Platform            string
}

func (r activeInventoryRow) isHomeAssistant() bool {
	if r.HasHALink || r.AdoptionProfile == stackkitcommand.HomeAssistantAdoptionProfile {
		return true
	}
	if installationID.MatchString(r.ConsentID) || installationID.MatchString(r.AdoptionID) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(r.Platform), "home-assistant") {
		return true
	}
	key := strings.ToLower(strings.TrimSpace(r.ServiceKey))
	return key == "homeassistant" || strings.HasPrefix(key, "home-assistant") || strings.HasPrefix(key, "home_assistant")
}

func (r activeInventoryRow) installationIdentity() (string, bool) {
	if r.HasConsent {
		if r.ContainerID != "" && r.ConsentContainer != r.ContainerID {
			return "", false
		}
		if r.ConsentID != "" && !installationID.MatchString(r.ConsentID) {
			return "", false
		}
	}
	if r.HasAdoption {
		if r.ContainerID != "" && r.AdoptionContainer != r.ContainerID {
			return "", false
		}
		if r.AdoptionID != "" && !installationID.MatchString(r.AdoptionID) {
			return "", false
		}
	}
	if r.LinkedID != "" && !installationID.MatchString(r.LinkedID) {
		return "", false
	}
	found := ""
	add := func(id string) bool {
		if id == "" {
			return true
		}
		if found != "" && found != id {
			return false
		}
		found = id
		return true
	}
	if r.HasConsent && !add(r.ConsentID) {
		return "", false
	}
	if r.HasAdoption && !add(r.AdoptionID) {
		return "", false
	}
	if !add(r.LinkedID) {
		return "", false
	}
	if r.HasConsent && r.ConsentID == "" {
		return "", false
	}
	if r.HasAdoption && r.AdoptionHasInstance && r.AdoptionID == "" {
		return "", false
	}
	if !installationID.MatchString(found) {
		return "", false
	}
	return found, true
}

func selectActiveInventoryInstallation(rows []activeInventoryRow, scope inventoryInstallationScope) (string, error) {
	if scope.Inconsistent {
		return "", ErrInstallationUnproven
	}
	serviceID := strings.TrimSpace(scope.ServiceID)
	containerID := strings.TrimSpace(scope.ContainerID)
	instanceRef := strings.TrimSpace(scope.InstanceRef)

	pinned := scope.InstallationIdentity
	if (pinned != "" && !installationID.MatchString(pinned)) || (containerID != "" && !isCanonicalContainerID(containerID)) {
		return "", ErrInstallationUnproven
	}
	var matched []activeInventoryRow
	explicit := serviceID != "" || containerID != ""
	for _, row := range rows {
		switch {
		case containerID != "":
			if row.ContainerID == containerID {
				matched = append(matched, row)
			}
		case serviceID != "":
			if row.ServiceID == serviceID {
				matched = append(matched, row)
			}
		case instanceRef != "" && (row.ServiceID == instanceRef || row.ContainerID == instanceRef || row.ServiceKey == instanceRef):
			matched = append(matched, row)
		}
	}
	if explicit {
		// A repeated container claim is ambiguous, even if the two
		// services report the same installation number.
		if len(matched) != 1 || (serviceID != "" && matched[0].ServiceID != serviceID) {
			return "", ErrInstallationUnproven
		}
	} else if len(matched) == 0 {
		for _, row := range rows {
			if row.isHomeAssistant() {
				matched = append(matched, row)
			}
		}
	}
	return resolveInventoryIdentity(matched, pinned, explicit)
}

// A manual connection and a Guard discovery may describe the same home.
// Discovery alone never proves its number. A passive row can coexist with
// a verified manual link on that node, but cannot inherit its identity.
func resolveInventoryIdentity(matched []activeInventoryRow, pinned string, explicit bool) (string, error) {
	var manual, guard *activeInventoryRow
	var resolved string
	for i := range matched {
		row := &matched[i]
		id, ok := row.installationIdentity()
		passive := !explicit && row.PassiveGuard && !row.HasConsent && !row.HasAdoption && !row.HasHALink && row.LinkedID == ""
		if !ok && !passive {
			return "", ErrInstallationUnproven
		}
		if ok && pinned != "" && id != pinned {
			if explicit || len(matched) == 1 {
				return "", ErrInstallationChanged
			}
			continue
		}
		if row.ManualLink {
			if manual != nil {
				return "", ErrInstallationUnproven
			}
			manual = row
		} else {
			if guard != nil {
				return "", ErrInstallationUnproven
			}
			guard = row
		}
		if ok {
			if resolved != "" && resolved != id {
				return "", ErrInstallationUnproven
			}
			resolved = id
		}
	}
	if resolved == "" || (manual != nil && guard != nil && (manual.NodeID == "" || manual.NodeID != guard.NodeID)) {
		return "", ErrInstallationUnproven
	}
	return resolved, nil
}

// activeInventoryInstallationTx resolves the single unambiguous Home Assistant
// installation identity from the current active inventory for scope. Stale
// inventory revisions, absent/removed/unobserved rows, deleted stacks,
// retiring servers, unapproved or revoked workers, missing identifiers, and
// ambiguous sibling rows all fail closed with ErrInstallationUnproven.
func activeInventoryInstallationTx(ctx context.Context, tx *sql.Tx, scope inventoryInstallationScope) (string, error) {
	if tx == nil || scope.Inconsistent ||
		strings.TrimSpace(scope.TenantID) == "" || strings.TrimSpace(scope.StackID) == "" ||
		(strings.TrimSpace(scope.RuntimeAgentID) == "" && strings.TrimSpace(scope.ServerID) == "" && strings.TrimSpace(scope.ServiceID) == "") {
		return "", ErrInstallationUnproven
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT v.id,
		       COALESCE(v.service_key, ''),
		       COALESCE(NULLIF(v.metadata_json->>'container_id', ''), NULLIF(v.metadata_json->'runtime_identity'->>'container_id', ''), ''),
		       COALESCE(jsonb_typeof(v.metadata_json->'application_consent') = 'object', false),
		       COALESCE(v.metadata_json->'application_consent'->>'container_id', ''),
		       COALESCE(v.metadata_json->'application_consent'->>'installation_identity', ''),
		       COALESCE(jsonb_typeof(v.metadata_json->'application_adoption') = 'object', false),
		       COALESCE(v.metadata_json->'application_adoption'->'source'->>'containerId', ''),
		       COALESCE(jsonb_typeof(v.metadata_json->'application_adoption'->'source'->'instance') = 'object', false),
		       COALESCE(v.metadata_json->'application_adoption'->'source'->'instance'->>'identity', ''),
		       COALESCE(v.metadata_json->'application_adoption'->>'profileRef', ''),
		       COALESCE(v.metadata_json->>'home_assistant_installation', ''),
		       (v.metadata_json->'home_assistant_observation' IS NOT NULL OR v.metadata_json->'home_assistant_installation' IS NOT NULL),
		       COALESCE(v.metadata_json->>'platform', ''),
		       COALESCE(v.node_id, v.server_id, ''),
		       v.server_id IS NULL AND v.node_id IS NOT NULL AND v.service_key = 'home-assistant'
		         AND v.source = 'observed' AND v.management_state = 'observed'
		         AND NOT jsonb_exists(v.metadata_json, 'runtime_agent_id')
		         AND COALESCE(jsonb_typeof(v.metadata_json->'home_assistant_observation') = 'object', false),
		       v.server_id IS NOT NULL AND v.source = 'observed' AND v.management_state = 'observed'
		         AND jsonb_exists(v.metadata_json, 'runtime_agent_id'),
		       v.metadata_json->'inventory_observed' IS NOT DISTINCT FROM 'false'::jsonb
		FROM services v
		JOIN stacks st ON st.tenant_id = v.tenant_id AND st.id = v.stack_id
			AND st.deleted_at IS NULL
			AND ($2 = '' OR st.owner_subject_id = $2)
		WHERE v.tenant_id = $1 AND v.stack_id = $3 AND ($6 = '' OR v.id = $6 OR ($7 <> '' AND
			COALESCE(NULLIF(v.metadata_json->>'container_id', ''), v.metadata_json->'runtime_identity'->>'container_id') = $7))
			AND lower(btrim(COALESCE(v.observed_state, ''))) NOT IN ('absent', 'removed')
			AND lower(btrim(COALESCE(v.status, ''))) NOT IN ('archived', 'decommissioned', 'removed')
			AND COALESCE(v.access_json->>'reason_code', '') <> 'discovery_service_absent'
			AND (
				lower(btrim(COALESCE(v.metadata_json->>'inventory_observed', ''))) <> 'false'
				-- Guard stamps every retained row, even links recorded by
				-- hand which Guard cannot observe. Check the original link
				-- identity below before admitting such a stamp.
				OR (v.server_id IS NULL AND v.node_id IS NOT NULL
					AND v.metadata_json->'inventory_observed' = 'false'::jsonb AND EXISTS (
						SELECT 1 FROM servers rs JOIN nodes rn
						  ON rn.tenant_id = rs.tenant_id AND rn.id = v.node_id AND rn.worker_id = rs.worker_id
						WHERE rs.tenant_id = v.tenant_id AND rs.stack_id = v.stack_id
						  AND rs.owner_subject_id = st.owner_subject_id AND rs.id = v.node_id
						  AND rs.inventory_revision > 0
						  AND rs.inventory_revision::text = v.metadata_json->>'inventory_revision'
					))
			)
			AND (
				(v.server_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM servers s
					JOIN workers w ON w.tenant_id = s.tenant_id AND w.id = s.worker_id
						AND w.stack_id = v.stack_id AND w.owner_subject_id = st.owner_subject_id
						AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')
					WHERE s.tenant_id = v.tenant_id AND s.id = v.server_id
						AND s.stack_id = v.stack_id AND s.owner_subject_id = st.owner_subject_id
						AND lower(btrim(COALESCE(s.lifecycle_state, ''))) NOT IN ('decommissioning','decommissioned')
						AND s.decommissioned_at IS NULL
						AND ($4 = '' OR s.worker_id = $4)
						AND ($5 = '' OR s.id = $5)
						AND (s.inventory_revision = 0 OR (
							CASE WHEN COALESCE(v.metadata_json->>'inventory_revision', '') ~ '^[0-9]{1,18}$'
								THEN (v.metadata_json->>'inventory_revision')::bigint END = s.inventory_revision
						))
				))
				OR (v.server_id IS NULL AND v.node_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM nodes n
					JOIN workers w ON w.tenant_id = n.tenant_id AND w.id = n.worker_id
						AND w.stack_id = v.stack_id AND w.owner_subject_id = st.owner_subject_id
						AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')
					WHERE n.tenant_id = v.tenant_id AND n.id = v.node_id AND n.stack_id = v.stack_id
						AND ($4 = '' OR n.worker_id = $4)
						AND ($5 = '' OR EXISTS (
							SELECT 1 FROM servers s
							WHERE s.tenant_id = v.tenant_id AND s.id = $5
								AND s.stack_id = v.stack_id AND s.owner_subject_id = st.owner_subject_id
								AND (s.id = v.node_id OR s.node_id = v.node_id)
								AND lower(btrim(COALESCE(s.lifecycle_state, ''))) NOT IN ('decommissioning','decommissioned')
								AND s.decommissioned_at IS NULL
								AND ($4 = '' OR s.worker_id = $4)
						))
						AND NOT EXISTS (
							SELECT 1 FROM servers ds
							WHERE ds.tenant_id = v.tenant_id AND ds.stack_id = v.stack_id
								AND (ds.id = v.node_id OR ds.node_id = v.node_id)
								AND (lower(btrim(COALESCE(ds.lifecycle_state, ''))) IN ('decommissioning','decommissioned') OR ds.decommissioned_at IS NOT NULL)
						)
						AND (NOT jsonb_exists(v.metadata_json, 'inventory_revision') OR NOT EXISTS (
							SELECT 1 FROM servers rs
							WHERE rs.tenant_id = v.tenant_id AND rs.stack_id = v.stack_id
								AND (rs.id = v.node_id OR rs.node_id = v.node_id)
								AND rs.inventory_revision > 0
								AND (CASE WHEN COALESCE(v.metadata_json->>'inventory_revision', '') ~ '^[0-9]{1,18}$'
									THEN (v.metadata_json->>'inventory_revision')::bigint END IS DISTINCT FROM rs.inventory_revision)
						))
				))
			)`,
		strings.TrimSpace(scope.TenantID),
		strings.TrimSpace(scope.OwnerID),
		strings.TrimSpace(scope.StackID),
		strings.TrimSpace(scope.RuntimeAgentID),
		strings.TrimSpace(scope.ServerID),
		strings.TrimSpace(scope.ServiceID),
		strings.TrimSpace(scope.ContainerID),
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var active []activeInventoryRow
	for rows.Next() {
		var r activeInventoryRow
		var unobserved bool
		if err = rows.Scan(
			&r.ServiceID, &r.ServiceKey, &r.ContainerID,
			&r.HasConsent, &r.ConsentContainer, &r.ConsentID,
			&r.HasAdoption, &r.AdoptionContainer, &r.AdoptionHasInstance, &r.AdoptionID, &r.AdoptionProfile,
			&r.LinkedID, &r.HasHALink, &r.Platform,
			&r.NodeID, &r.ManualLink, &r.PassiveGuard, &unobserved,
		); err != nil {
			return "", err
		}
		if r.ManualLink && r.ServiceID != runtimeidentity.ServiceID(scope.StackID, r.NodeID, "home-assistant", "default") {
			return "", ErrInstallationUnproven
		}
		if unobserved && !r.ManualLink {
			continue
		}
		active = append(active, r)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	return selectActiveInventoryInstallation(active, scope)
}

func isCanonicalContainerID(raw string) bool {
	s := strings.TrimSpace(raw)
	return len(s) == 64 && isHexLower(s)
}

func bindingContainerIdentity(b *OwnerBinding) (containerID string, inconsistent bool) {
	if b == nil {
		return "", false
	}
	var recoveryContainer, refContainer string
	if b.Instance != nil && b.Instance.Recovery != nil {
		if cid := strings.TrimSpace(b.Instance.Recovery.ContainerID); cid != "" {
			if !isCanonicalContainerID(cid) {
				return "", true
			}
			recoveryContainer = cid
		}
	}
	if ref := strings.TrimSpace(b.Target.InstanceRef); isCanonicalContainerID(ref) {
		refContainer = ref
	}
	if recoveryContainer != "" && refContainer != "" && recoveryContainer != refContainer {
		return "", true
	}
	if recoveryContainer != "" {
		return recoveryContainer, false
	}
	return refContainer, false
}

func bindingInventoryScope(b *OwnerBinding, ownerOverride string) inventoryInstallationScope {
	if b == nil {
		return inventoryInstallationScope{Inconsistent: true}
	}
	owner := strings.TrimSpace(b.OwnerID)
	if override := strings.TrimSpace(ownerOverride); override != "" {
		if owner != "" && owner != override {
			return inventoryInstallationScope{Inconsistent: true}
		}
		owner = override
	}
	cid, inconsistent := bindingContainerIdentity(b)
	return inventoryInstallationScope{
		TenantID:       strings.TrimSpace(b.TenantID),
		OwnerID:        owner,
		StackID:        strings.TrimSpace(b.StackID),
		RuntimeAgentID: strings.TrimSpace(b.RuntimeAgentID),
		ContainerID:    cid,
		InstanceRef:    strings.TrimSpace(b.Target.InstanceRef),
		Inconsistent:   inconsistent,
	}
}

func targetInventoryScope(t AdoptedTarget) inventoryInstallationScope {
	instanceRef := strings.TrimSpace(t.ServiceKey)
	if t.ServiceID != "" {
		instanceRef = strings.TrimSpace(t.ServiceID)
	}
	return inventoryInstallationScope{
		TenantID:       strings.TrimSpace(t.TenantID),
		OwnerID:        strings.TrimSpace(t.OwnerID),
		StackID:        strings.TrimSpace(t.StackID),
		RuntimeAgentID: strings.TrimSpace(t.WorkerID),
		ServerID:       strings.TrimSpace(t.ServerID),
		ServiceID:      strings.TrimSpace(t.ServiceID),
		ContainerID:    strings.TrimSpace(t.ContainerID),
		InstanceRef:    instanceRef,
	}
}

func requestInventoryScope(tenant, owner, stack, runtimeAgentID string, reqRaw []byte) inventoryInstallationScope {
	var parsed struct {
		RuntimeTargets []struct {
			InstanceRef string `json:"instance_ref"`
			ContainerID string `json:"container_id"`
		} `json:"runtime_targets"`
	}
	if len(reqRaw) == 0 || json.Unmarshal(reqRaw, &parsed) != nil || len(parsed.RuntimeTargets) != 1 {
		return inventoryInstallationScope{Inconsistent: true}
	}
	target := parsed.RuntimeTargets[0]
	instanceRef := strings.TrimSpace(target.InstanceRef)
	containerID := strings.TrimSpace(target.ContainerID)
	inconsistent := false
	if containerID != "" && !isCanonicalContainerID(containerID) {
		inconsistent = true
	}
	if isCanonicalContainerID(instanceRef) {
		if containerID != "" && containerID != instanceRef {
			inconsistent = true
		}
		containerID = instanceRef
	}
	return inventoryInstallationScope{
		TenantID:       strings.TrimSpace(tenant),
		OwnerID:        strings.TrimSpace(owner),
		StackID:        strings.TrimSpace(stack),
		RuntimeAgentID: strings.TrimSpace(runtimeAgentID),
		ContainerID:    containerID,
		InstanceRef:    instanceRef,
		Inconsistent:   inconsistent,
	}
}

// verifyBindingInstallation checks detachment (for observed bindings), resolves
// the binding's current active inventory installation identity in Postgres, and
// proves live that the answering Home Assistant matches it. No DB transaction
// is held open during network I/O.
func verifyBindingInstallation(ctx context.Context, db *sql.DB, b *OwnerBinding, ownerOverride, pinnedInstallation string) (string, error) {
	return verifyScopedBindingInstallation(ctx, db, b, bindingInventoryScope(b, ownerOverride), pinnedInstallation)
}

func verifyScopedBindingInstallation(ctx context.Context, db *sql.DB, b *OwnerBinding, scope inventoryInstallationScope, pinnedInstallation string) (string, error) {
	if b == nil || b.Instance == nil || b.Instance.Core == nil {
		return "", ErrUnauthorized
	}
	if !b.Instance.requiresObservedInstallation() {
		return "", nil
	}
	if db == nil || strings.TrimSpace(b.TenantID) == "" {
		return "", ErrUnauthorized
	}
	tx, err := tenantcontext.Database(ctx, db).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, b.TenantID); err != nil {
		_ = tx.Rollback()
		return "", err
	}
	if owner := strings.TrimSpace(scope.OwnerID); owner != "" {
		owned, ownErr := ownsStack(ctx, tx, b.TenantID, b.StackID, owner)
		if ownErr != nil {
			_ = tx.Rollback()
			return "", ownErr
		}
		if !owned {
			_ = tx.Rollback()
			return "", ErrUnauthorized
		}
	}
	if b.Instance.ManagementScope != managementScopeManaged {
		detached, detErr := fileDetached(ctx, tx, b)
		if detErr != nil {
			_ = tx.Rollback()
			return "", detErr
		}
		if detached {
			_ = tx.Rollback()
			return "", ErrDetached
		}
	}
	activeID, err := activeInventoryInstallationTx(ctx, tx, scope)
	_ = tx.Rollback()
	if err != nil {
		return "", err
	}
	if pinnedInstallation != "" {
		if activeID, err = requireKnownInstallation(activeID, pinnedInstallation); err != nil {
			return "", err
		}
	}
	return b.Instance.Core.proveInstallation(ctx, activeID)
}

// verifyObservedCandidateInstallationTx verifies in the active transaction that
// BOTH target and the selected operator-file binding resolve to the exact same
// single active inventory installation identity (and agree with target.InstallationIdentity
// when supplied).
func verifyObservedCandidateInstallationTx(ctx context.Context, tx *sql.Tx, target AdoptedTarget, selected observedHACandidate) (string, error) {
	targetID, err := activeInventoryInstallationTx(ctx, tx, targetInventoryScope(target))
	if err != nil {
		return "", err
	}
	if want := strings.TrimSpace(target.InstallationIdentity); want != "" {
		if targetID, err = requireKnownInstallation(targetID, want); err != nil {
			return "", err
		}
	}
	if selected.Binding == nil {
		return "", ErrInstallationUnproven
	}
	scope := bindingInventoryScope(selected.Binding, target.OwnerID)
	if scope.Inconsistent || scope.TenantID != strings.TrimSpace(target.TenantID) || scope.StackID != strings.TrimSpace(target.StackID) ||
		(target.WorkerID != "" && scope.RuntimeAgentID != target.WorkerID) ||
		(target.ServerID != "" && selected.ServerID != "" && selected.ServerID != target.ServerID) {
		return "", ErrInstallationUnproven
	}
	// The file must prove its own installation on this server. Never copy
	// the target's service or installation identity into an unpinned file.
	scope.ServerID = strings.TrimSpace(target.ServerID)
	bindingID, err := activeInventoryInstallationTx(ctx, tx, scope)
	if err != nil {
		return "", err
	}
	return requireKnownInstallation(targetID, bindingID)
}
