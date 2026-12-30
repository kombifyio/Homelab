package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// executionNodeRoleMetadataKey holds the owner's per-server AP19.6 execution
// node role record (`kombify.execution-node-role.v1`) in server runtime
// metadata. It is written solely by control-plane authority via the owner's
// own switch; Guards cannot mutate it (platform-m7jq8m.12).
const (
	executionNodeRoleMetadataKey       = "execution_node_role"
	executionNodeRoleSchemaV1          = "kombify.execution-node-role.v1"
	executionNodeEnvironmentIDPrefix   = "execution-node:"
	executionNodeRoleMaxScopes         = 8
	executionNodeRoleMaxDisplayName    = 64
	executionNodeRoleReasonUnavailable = "execution_node_role_state_unavailable"
	executionNodeRoleReasonNotSaved    = "execution_node_role_not_saved"
	executionNodeRoleReasonRevConflict = "revision_conflict"
)

// Canonical scope ordering matching @kombiverselabs/execution-contracts.
var executionNodeAllScopes = []string{
	"workspace.read",
	"workspace.write",
	"terminal.exec",
	"network.egress",
	"browser.control",
	"server.dispatch",
	"payment.authorize",
	"artifact.publish",
}

// Implied scopes per permission mode (matching role.ts).
// full-local never implicitly grants server.dispatch, payment.authorize or artifact.publish.
var errExecutionNodeActorNotOwner = errors.New("execution node role actor is no longer the server owner")

var executionNodeImpliedScopes = map[string][]string{
	"supervised":   {"workspace.read"},
	"edit-enabled": {"workspace.read", "workspace.write"},
	"autonomous":   {"workspace.read", "workspace.write", "terminal.exec", "network.egress"},
	"full-local":   {"workspace.read", "workspace.write", "terminal.exec", "network.egress", "browser.control"},
}

// ExecutionNodeRoleV1 matches packages/execution-contracts/src/execution-node/role.ts
// so the persisted record can be written directly to KOMBIFY_CONNECT_EXECUTION_NODE_ROLE_FILE.
type ExecutionNodeRoleV1 struct {
	Schema            string   `json:"schema"`
	ServerID          string   `json:"serverId"`
	DisplayName       string   `json:"displayName"`
	Enabled           bool     `json:"enabled"`
	PermissionMode    string   `json:"permissionMode"`
	GrantedScopes     []string `json:"grantedScopes"`
	SwitchedBySubject string   `json:"switchedBySubject"`
	SwitchedAt        string   `json:"switchedAt"`
	Revision          int64    `json:"revision"`
}

type serverExecutionNodeRoleResponse struct {
	ServerID          string               `json:"server_id"`
	EnvironmentID     string               `json:"environment_id,omitempty"`
	Configured        bool                 `json:"configured"`
	Enabled           bool                 `json:"enabled"`
	PermissionMode    string               `json:"permission_mode"`
	GrantedScopes     []string             `json:"granted_scopes"`
	DisplayName       string               `json:"display_name,omitempty"`
	SwitchedBySubject string               `json:"switched_by_subject,omitempty"`
	SwitchedAt        string               `json:"switched_at,omitempty"`
	Revision          int64                `json:"revision"`
	Role              *ExecutionNodeRoleV1 `json:"role,omitempty"`
}

type setServerExecutionNodeRoleRequest struct {
	Enabled          *bool     `json:"enabled"`
	PermissionMode   string    `json:"permission_mode,omitempty"`
	GrantedScopes    *[]string `json:"granted_scopes,omitempty"`
	DisplayName      string    `json:"display_name,omitempty"`
	ExpectedRevision *int64    `json:"expected_revision,omitempty"`
}

func executionNodeValidLabel(value string, max int) bool {
	if value == "" || utf8.RuneCountInString(value) > max || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func executionNodeValidateScopes(scopes []string) ([]string, string) {
	if len(scopes) > executionNodeRoleMaxScopes {
		return nil, "scope_too_many"
	}
	seen := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		if !slices.Contains(executionNodeAllScopes, scope) {
			return nil, "scope_unknown"
		}
		if _, dup := seen[scope]; dup {
			return nil, "scope_duplicate"
		}
		seen[scope] = struct{}{}
	}
	ordered := make([]string, 0, len(seen))
	for _, scope := range executionNodeAllScopes {
		if _, ok := seen[scope]; ok {
			ordered = append(ordered, scope)
		}
	}
	return ordered, ""
}

func executionNodeRoleFromMetadata(server controlplane.ServerRuntime) (*ExecutionNodeRoleV1, error) {
	role, ownerMismatch, err := executionNodeRoleFromMetadataInspect(server)
	if err != nil {
		return nil, err
	}
	if ownerMismatch {
		return nil, fmt.Errorf("server %s execution node role owner mismatch", server.ID)
	}
	return role, nil
}

// executionNodeRoleFromMetadataInspect parses the stored role and separately
// signals when SwitchedBySubject no longer matches server.OwnerSubjectID so
// reads fail closed while the current owner's PUT can recover and continue the
// revision monotonically without inheriting prior-owner grants.
func executionNodeRoleFromMetadataInspect(server controlplane.ServerRuntime) (*ExecutionNodeRoleV1, bool, error) {
	raw, present := server.Metadata[executionNodeRoleMetadataKey]
	if !present || raw == nil {
		return nil, false, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, false, fmt.Errorf("encode stored execution node role: %w", err)
	}
	var role ExecutionNodeRoleV1
	if err := json.Unmarshal(encoded, &role); err != nil {
		return nil, false, fmt.Errorf("decode stored execution node role: %w", err)
	}
	if role.Schema != executionNodeRoleSchemaV1 || role.ServerID != server.ID || role.Revision < 1 {
		return nil, false, fmt.Errorf("server %s has invalid execution node role metadata", server.ID)
	}
	if _, ok := executionNodeImpliedScopes[role.PermissionMode]; !ok {
		return nil, false, fmt.Errorf("server %s has unknown execution node permission mode", server.ID)
	}
	if !executionNodeValidLabel(role.DisplayName, executionNodeRoleMaxDisplayName) ||
		!executionNodeValidLabel(role.SwitchedBySubject, 256) {
		return nil, false, fmt.Errorf("server %s has invalid execution node role labels", server.ID)
	}
	if _, err := time.Parse(time.RFC3339, role.SwitchedAt); err != nil {
		return nil, false, fmt.Errorf("server %s has invalid execution node role timestamp", server.ID)
	}
	ordered, reason := executionNodeValidateScopes(role.GrantedScopes)
	if reason != "" {
		return nil, false, fmt.Errorf("server %s has invalid execution node role scopes (%s)", server.ID, reason)
	}
	role.GrantedScopes = ordered
	ownerMismatch := server.OwnerSubjectID != "" && role.SwitchedBySubject != server.OwnerSubjectID
	return &role, ownerMismatch, nil
}

func executionNodeRoleResponseFor(server controlplane.ServerRuntime, role *ExecutionNodeRoleV1) serverExecutionNodeRoleResponse {
	if role == nil {
		return serverExecutionNodeRoleResponse{
			ServerID:       server.ID,
			Configured:     false,
			Enabled:        false,
			PermissionMode: "supervised",
			GrantedScopes:  []string{},
			DisplayName:    defaultExecutionNodeDisplayName(server),
			Revision:       0,
		}
	}
	envID := ""
	if role.Enabled {
		envID = executionNodeEnvironmentIDPrefix + role.ServerID
	}
	return serverExecutionNodeRoleResponse{
		ServerID:          role.ServerID,
		EnvironmentID:     envID,
		Configured:        true,
		Enabled:           role.Enabled,
		PermissionMode:    role.PermissionMode,
		GrantedScopes:     role.GrantedScopes,
		DisplayName:       role.DisplayName,
		SwitchedBySubject: role.SwitchedBySubject,
		SwitchedAt:        role.SwitchedAt,
		Revision:          role.Revision,
		Role:              role,
	}
}

func defaultExecutionNodeDisplayName(server controlplane.ServerRuntime) string {
	candidate := strings.TrimSpace(server.Name)
	if candidate == "" {
		candidate = strings.TrimSpace(server.ID)
	}
	if runes := []rune(candidate); len(runes) > executionNodeRoleMaxDisplayName {
		candidate = strings.TrimSpace(string(runes[:executionNodeRoleMaxDisplayName]))
	}
	if !executionNodeValidLabel(candidate, executionNodeRoleMaxDisplayName) {
		return "homelab-server"
	}
	return candidate
}

func parseExecutionNodeIfMatch(value string) (*int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	value = strings.TrimPrefix(value, "W/")
	value = strings.Trim(strings.TrimSpace(value), `"`)
	rev, err := strconv.ParseInt(value, 10, 64)
	if err != nil || rev < 0 {
		return nil, errors.New("If-Match must be a non-negative integer role revision")
	}
	return &rev, nil
}

// executionNodeRoleRead returns the server's execution node role state.
// Agents and owners may read it; a corrupted record fails closed with 503.
func (h serverRuntimeHandlers) executionNodeRoleRead(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.execution-node-role")
	if err != nil || server == nil {
		return err
	}
	role, stateErr := executionNodeRoleFromMetadata(*server)
	if stateErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The execution node role cannot be read; execution node work is refused",
			map[string]any{inventoryReasonCodeField: executionNodeRoleReasonUnavailable})
	}
	resp := executionNodeRoleResponseFor(*server, role)
	e.Response.Header().Set("ETag", fmt.Sprintf(`"%d"`, resp.Revision))
	e.Response.Header().Set("Cache-Control", "no-store")
	return httpx.Success(e, http.StatusOK, resp)
}

// executionNodeRoleSet is the owner's per-server switch for the AP19.6
// execution node role. No agent, OBO token, machine or API key can turn it on,
// and every write is compare-and-set on the role revision.
func (h serverRuntimeHandlers) executionNodeRoleSet(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.execution-node-role")
	if err != nil || server == nil {
		return err
	}
	var request setServerExecutionNodeRoleRequest
	bindErr := e.BindBody(&request)
	validBool := bindErr == nil && request.Enabled != nil
	ownerID, _, _ := authenticatedUser(e)
	if !agentActionsSwitchAdmitted(e, *server, ownerID, validBool && !*request.Enabled) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"The execution node role is the owner's own switch",
			map[string]any{inventoryReasonCodeField: terminalReasonOwnerSessionRequired})
	}
	if bindErr != nil {
		return httpx.BadRequest(e, "Invalid request body", map[string]any{inventoryReasonCodeField: "request_body_invalid"})
	}
	if !validBool {
		return httpx.BadRequest(e, "Send enabled as true or false", map[string]any{inventoryReasonCodeField: "enabled_invalid"})
	}
	expectedRevision, headerErr := parseExecutionNodeIfMatch(e.Request.Header.Get("If-Match"))
	if headerErr != nil {
		return httpx.BadRequest(e, headerErr.Error(), map[string]any{inventoryReasonCodeField: "invalid_if_match"})
	}
	if request.ExpectedRevision != nil {
		if *request.ExpectedRevision < 0 {
			return httpx.BadRequest(e, "expected_revision must be non-negative", map[string]any{inventoryReasonCodeField: "revision_invalid"})
		}
		if expectedRevision != nil && *expectedRevision != *request.ExpectedRevision {
			return httpx.BadRequest(e, "If-Match and expected_revision must match", map[string]any{inventoryReasonCodeField: "revision_mismatch"})
		}
		expectedRevision = request.ExpectedRevision
	}
	if expectedRevision == nil {
		return httpx.BadRequest(e, "expected_revision or If-Match is required", map[string]any{inventoryReasonCodeField: "expected_revision_required"})
	}

	currentRole, ownerMismatch, stateErr := executionNodeRoleFromMetadataInspect(*server)
	if stateErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The execution node role cannot be read",
			map[string]any{inventoryReasonCodeField: executionNodeRoleReasonUnavailable})
	}
	var currentRevision int64
	if currentRole != nil {
		currentRevision = currentRole.Revision
	}
	if currentRevision != *expectedRevision {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Execution node role revision does not match expected_revision",
			map[string]any{inventoryReasonCodeField: executionNodeRoleReasonRevConflict, "current_revision": currentRevision})
	}

	var mode string
	var scopes []string
	var displayName string
	if !*request.Enabled {
		// Switching off preserves the stored grants and display name (role.ts)
		// and prevents a bearer turning off from mutating permissionMode or
		// grantedScopes under the owner's attribution. When recovering from an
		// owner-mismatched record, never inherit prior-owner grants.
		if request.PermissionMode != "" || request.GrantedScopes != nil || request.DisplayName != "" {
			return httpx.BadRequest(e, "Switching off preserves existing permission_mode, granted_scopes and display_name; omit them when enabled is false",
				map[string]any{inventoryReasonCodeField: "disable_fields_not_allowed"})
		}
		if currentRole != nil && !ownerMismatch {
			mode = currentRole.PermissionMode
			scopes = slices.Clone(currentRole.GrantedScopes)
			displayName = currentRole.DisplayName
		} else {
			mode = "supervised"
			scopes = []string{}
			displayName = defaultExecutionNodeDisplayName(*server)
		}
	} else {
		mode = strings.TrimSpace(request.PermissionMode)
		implied, modeOK := executionNodeImpliedScopes[mode]
		if !modeOK {
			return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
				"permission_mode must be supervised, edit-enabled, autonomous, or full-local",
				map[string]any{inventoryReasonCodeField: "permission_mode_invalid"})
		}
		if request.GrantedScopes != nil {
			var reason string
			scopes, reason = executionNodeValidateScopes(*request.GrantedScopes)
			if reason != "" {
				return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
					"granted_scopes contains invalid or duplicate execution scopes",
					map[string]any{inventoryReasonCodeField: reason})
			}
		} else {
			scopes = slices.Clone(implied)
		}
		displayName = request.DisplayName
		if displayName == "" {
			if currentRole != nil && !ownerMismatch {
				displayName = currentRole.DisplayName
			} else {
				displayName = defaultExecutionNodeDisplayName(*server)
			}
		}
		if !executionNodeValidLabel(displayName, executionNodeRoleMaxDisplayName) {
			return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
				"display_name must be 1 to 64 printable characters without leading or trailing spaces",
				map[string]any{inventoryReasonCodeField: "display_name_invalid"})
		}
	}
	if !executionNodeValidLabel(ownerID, 256) || ownerID != server.OwnerSubjectID {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Only the server owner can switch the execution node role",
			map[string]any{inventoryReasonCodeField: "actor_not_owner"})
	}

	nextRole := ExecutionNodeRoleV1{
		Schema:            executionNodeRoleSchemaV1,
		ServerID:          server.ID,
		DisplayName:       displayName,
		Enabled:           *request.Enabled,
		PermissionMode:    mode,
		GrantedScopes:     scopes,
		SwitchedBySubject: ownerID,
		SwitchedAt:        h.now().UTC().Format(time.RFC3339),
		Revision:          currentRevision + 1,
	}

	updated, persistErr := persistExecutionNodeRole(e.Request.Context(), h.store, h.now, *server, ownerID, *expectedRevision, nextRole)
	if errors.Is(persistErr, errExecutionNodeActorNotOwner) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Only the server owner can switch the execution node role",
			map[string]any{inventoryReasonCodeField: "actor_not_owner"})
	}
	if errors.Is(persistErr, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Execution node role was changed concurrently; reload and retry",
			map[string]any{inventoryReasonCodeField: executionNodeRoleReasonRevConflict})
	}
	if persistErr != nil {
		httpx.RecordDependencyFailure(e, "servers.execution-node-role.set", persistErr)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The execution node role could not be saved",
			map[string]any{inventoryReasonCodeField: executionNodeRoleReasonNotSaved})
	}
	slog.Warn("server_execution_node_role_changed",
		"tenant_id", server.TenantID,
		"server_id", server.ID,
		"enabled", nextRole.Enabled,
		"permission_mode", nextRole.PermissionMode,
		"revision", nextRole.Revision,
		"actor", ownerID,
	)
	resp := executionNodeRoleResponseFor(*updated, &nextRole)
	e.Response.Header().Set("ETag", fmt.Sprintf(`"%d"`, nextRole.Revision))
	e.Response.Header().Set("Cache-Control", "no-store")
	return httpx.Success(e, http.StatusOK, resp)
}

func persistExecutionNodeRole(
	ctx context.Context,
	servers controlplane.ServerRuntimeStore,
	now func() time.Time,
	server controlplane.ServerRuntime,
	ownerID string,
	expectedRoleRevision int64,
	nextRole ExecutionNodeRoleV1,
) (*controlplane.ServerRuntime, error) {
	events, ok := servers.(controlplane.ServerEventStore)
	if !ok {
		return nil, errors.New("canonical server event store unavailable")
	}
	rawBytes, err := json.Marshal(nextRole)
	if err != nil {
		return nil, err
	}
	var roleMap map[string]any
	if err := json.Unmarshal(rawBytes, &roleMap); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		current, err := servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || current == nil {
			return nil, firstNonNilError(err, controlplane.ErrNotFound)
		}
		if current.OwnerSubjectID != ownerID {
			return nil, errExecutionNodeActorNotOwner
		}
		stored, _, parseErr := executionNodeRoleFromMetadataInspect(*current)
		if parseErr != nil {
			return nil, parseErr
		}
		var currentRoleRev int64
		if stored != nil {
			currentRoleRev = stored.Revision
		}
		if currentRoleRev != expectedRoleRevision {
			return nil, controlplane.ErrConflict
		}
		_, err = events.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision,
			Generation: current.Generation, Authority: controlplane.ServerEventAuthorityControlPlane,
			Source: "server-access", SourceID: "server-access", ObservedAt: now().UTC(),
			Runtime: controlplane.ServerRuntime{Metadata: map[string]any{executionNodeRoleMetadataKey: roleMap}},
		})
		if errors.Is(err, controlplane.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		updated, err := servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || updated == nil {
			return nil, firstNonNilError(err, controlplane.ErrNotFound)
		}
		return updated, nil
	}
	return nil, controlplane.ErrConflict
}
