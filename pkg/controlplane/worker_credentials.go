package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

const (
	WorkerCredentialTokenSHA256ResourceKey       = "agent_token_sha256"
	WorkerCredentialIdempotencySHA256ResourceKey = "enrollment_idempotency_sha256"
	WorkerCredentialRequestSHA256ResourceKey     = "enrollment_request_sha256"
	WorkerCredentialGenerationResourceKey        = "credential_generation"
)

var qualifiedColumnPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*\.[a-z_][a-z0-9_]*$`)

var workerCredentialSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// WorkerCredentialState is the non-reversible durable state for one runtime
// agent credential generation. Raw credentials and idempotency keys are never
// persisted.
type WorkerCredentialState struct {
	TokenSHA256       string
	IdempotencySHA256 string
	RequestSHA256     string
	Generation        int64
}

// WorkerCredentialCAS atomically advances one tenant-scoped worker credential
// from Expected to Next. Next must be exactly Expected.Generation+1.
type WorkerCredentialCAS struct {
	TenantID string
	WorkerID string
	Expected WorkerCredentialState
	Next     WorkerCredentialState
}

// WorkerCredentialStore is deliberately separate from WorkerStore so tests and
// read-only consumers do not accidentally acquire credential mutation
// authority. Enrollment composition requires both interfaces.
type WorkerCredentialStore interface {
	CompareAndSwapWorkerCredential(ctx context.Context, command WorkerCredentialCAS) (*Worker, error)
}

// WorkerCredentialStateFromWorker decodes reserved credential metadata without
// treating unrelated worker resources as credential authority.
func WorkerCredentialStateFromWorker(worker Worker) (WorkerCredentialState, error) {
	resources := worker.Resources
	state := WorkerCredentialState{
		TokenSHA256:       strings.TrimSpace(stringValue(resources[WorkerCredentialTokenSHA256ResourceKey])),
		IdempotencySHA256: strings.TrimSpace(stringValue(resources[WorkerCredentialIdempotencySHA256ResourceKey])),
		RequestSHA256:     strings.TrimSpace(stringValue(resources[WorkerCredentialRequestSHA256ResourceKey])),
	}
	generation, err := workerCredentialGeneration(resources[WorkerCredentialGenerationResourceKey])
	if err != nil {
		return WorkerCredentialState{}, err
	}
	state.Generation = generation
	return state, nil
}

// CommandAuthorityGeneration is the credential generation that command,
// candidate-install and connector authority for this worker binds to, and
// whether that authority is admitted (kombify-StackKits-4czp). An opaque
// credential starts at generation 1 and is admitted as before. Generation 0 is
// a key-bound Guard that was never rotated and holds no opaque credential, but
// a legacy bearer worker whose hash sits on the worker row reads generation 0
// too. So 0 is admitted only when the worker last proved its host key and that
// identity is bound; boundIdentity is read only then. Unreadable credential
// state is never admitted.
func CommandAuthorityGeneration(worker Worker, boundIdentity func() (*WorkerIdentity, error)) (int64, bool) {
	state, err := WorkerCredentialStateFromWorker(worker)
	if err != nil {
		return -1, false
	}
	if state.Generation > 0 {
		return state.Generation, true
	}
	if boundIdentity == nil {
		return 0, false
	}
	identity, err := boundIdentity()
	return 0, err == nil && WorkerProvedHostKey(worker, identity)
}

// AutomaticUpdateCredentialGeneration returns the credential generation that
// automatic-update authority binds to, or (-1, false) when credential state is
// unreadable or carries CAS rotation metadata without a positive generation. A
// pairing-enrolled first-generation host legitimately stores agent_token_sha256
// with an absent generation field and no CAS request or idempotency digests.
func AutomaticUpdateCredentialGeneration(worker Worker) (int64, bool) {
	state, err := WorkerCredentialStateFromWorker(worker)
	if err != nil {
		return -1, false
	}
	_, hasReq := worker.Resources[WorkerCredentialRequestSHA256ResourceKey]
	_, hasIdem := worker.Resources[WorkerCredentialIdempotencySHA256ResourceKey]
	if state.Generation == 0 && (hasReq || hasIdem) {
		return -1, false
	}
	return state.Generation, true
}

// automaticUpdateHostKeyGenerationSQL enforces host-key binding across every
// generation and admits generation 0 only for a key-bound unrotated host (with
// no CAS rotation request/idempotency metadata). A pairing-enrolled
// first-generation host legitimately carries agent_token_sha256 without a
// credential_generation field.
func automaticUpdateHostKeyGenerationSQL(workerAlias, generationParam, requestParam, idempotencyParam string) string {
	return workerAlias + `.capabilities_json->>'identity_binding'='` + IdentityBindingHostKey + `'
   AND (COALESCE(` + workerAlias + `.resources_json->>` + generationParam + `::text,'0')<>'0' OR
       (` + GenerationZeroKeyBoundSQL(workerAlias+".tenant_id", workerAlias+".id") + `
        AND NOT (COALESCE(` + workerAlias + `.resources_json,'{}'::jsonb) ?| ARRAY[` + requestParam + `::text,` + idempotencyParam + `::text])))`
}

// WorkerProvedHostKey reports whether the worker last authenticated with its
// host key (identity_binding host_key in its recorded state) and that key's
// identity is bound.
func WorkerProvedHostKey(worker Worker, identity *WorkerIdentity) bool {
	binding, _ := worker.Capabilities["identity_binding"].(string)
	return strings.TrimSpace(binding) == IdentityBindingHostKey && identity != nil &&
		identity.State == WorkerIdentityBound && identity.WorkerID == worker.ID && identity.TenantID == worker.TenantID
}

// GenerationZeroKeyBoundSQL is CommandAuthorityGeneration's generation-0
// admission for a tenant-scoped query over recorded evidence: the worker named
// by the tenant and worker columns still reads credential generation 0 (no
// opaque credential; any other or unreadable value refuses), last proved its
// host key, and its identity is bound. The column arguments are the caller's
// fixed qualified column names (alias.column), never input; anything else
// panics.
func GenerationZeroKeyBoundSQL(tenantColumn, workerColumn string) string {
	if !qualifiedColumnPattern.MatchString(tenantColumn) || !qualifiedColumnPattern.MatchString(workerColumn) {
		panic("controlplane: GenerationZeroKeyBoundSQL takes fixed qualified column names")
	}
	key := strings.ReplaceAll(WorkerCredentialGenerationResourceKey, "'", "''")
	return `EXISTS (SELECT 1 FROM workers hk_w JOIN worker_identities hk_i ON hk_i.tenant_id=hk_w.tenant_id AND hk_i.worker_id=hk_w.id
		WHERE hk_w.tenant_id=` + tenantColumn + ` AND hk_w.id=` + workerColumn + `
		AND COALESCE(hk_w.resources_json->'` + key + `','null'::jsonb) IN ('null'::jsonb,'0'::jsonb,'"0"'::jsonb)
		AND hk_w.capabilities_json->>'identity_binding'='` + IdentityBindingHostKey + `' AND hk_i.state='` + WorkerIdentityBound + `')`
}

func normalizeWorkerCredentialCAS(command WorkerCredentialCAS) (WorkerCredentialCAS, error) {
	command.TenantID = strings.TrimSpace(command.TenantID)
	command.WorkerID = strings.TrimSpace(command.WorkerID)
	command.Expected.TokenSHA256 = strings.TrimSpace(command.Expected.TokenSHA256)
	command.Expected.IdempotencySHA256 = strings.TrimSpace(command.Expected.IdempotencySHA256)
	command.Expected.RequestSHA256 = strings.TrimSpace(command.Expected.RequestSHA256)
	command.Next.TokenSHA256 = strings.TrimSpace(command.Next.TokenSHA256)
	command.Next.IdempotencySHA256 = strings.TrimSpace(command.Next.IdempotencySHA256)
	command.Next.RequestSHA256 = strings.TrimSpace(command.Next.RequestSHA256)
	if command.TenantID == "" || command.WorkerID == "" {
		return command, fmt.Errorf("%w: tenant and worker are required", ErrConflict)
	}
	if command.Expected.Generation < 0 || command.Next.Generation != command.Expected.Generation+1 {
		return command, fmt.Errorf("%w: credential generation must advance exactly once", ErrConflict)
	}
	for name, digest := range map[string]string{
		"token": command.Next.TokenSHA256, "idempotency": command.Next.IdempotencySHA256,
		"request": command.Next.RequestSHA256,
	} {
		if !workerCredentialSHA256Pattern.MatchString(digest) {
			return command, fmt.Errorf("%w: %s digest must be lowercase SHA-256", ErrConflict, name)
		}
	}
	return command, nil
}

func workerCredentialStateEqual(left, right WorkerCredentialState) bool {
	return left.Generation == right.Generation &&
		left.TokenSHA256 == right.TokenSHA256 &&
		left.IdempotencySHA256 == right.IdempotencySHA256 &&
		left.RequestSHA256 == right.RequestSHA256
}

func workerCredentialResources(state WorkerCredentialState) map[string]any {
	return map[string]any{
		WorkerCredentialTokenSHA256ResourceKey:       state.TokenSHA256,
		WorkerCredentialIdempotencySHA256ResourceKey: state.IdempotencySHA256,
		WorkerCredentialRequestSHA256ResourceKey:     state.RequestSHA256,
		WorkerCredentialGenerationResourceKey:        state.Generation,
	}
}

// preserveWorkerCredentialResources prevents generic heartbeat/inventory
// upserts from replacing or deleting credential authority, and the StackKits
// target, update setting and started update Homelab owns, on an existing row.
func preserveWorkerCredentialResources(existing, incoming map[string]any) map[string]any {
	out := cloneMap(incoming)
	if out == nil {
		out = map[string]any{}
	}
	for _, key := range []string{
		WorkerCredentialTokenSHA256ResourceKey,
		WorkerCredentialIdempotencySHA256ResourceKey,
		WorkerCredentialRequestSHA256ResourceKey,
		WorkerCredentialGenerationResourceKey,
		WorkerStackKitsTargetResourceKey,
		WorkerStackKitsUpdateBehaviorResourceKey,
		WorkerStackKitsUpdateAttemptResourceKey,
		workerAppliedStateReadKey,
		WorkerTenantRebindResourceKey,
	} {
		delete(out, key)
		if value, ok := existing[key]; ok {
			out[key] = value
		}
	}
	return out
}

func workerCredentialGeneration(value any) (int64, error) {
	if value == nil {
		return 0, nil
	}
	switch typed := value.(type) {
	case int:
		if typed < 0 {
			break
		}
		return int64(typed), nil
	case int32:
		if typed < 0 {
			break
		}
		return int64(typed), nil
	case int64:
		if typed < 0 {
			break
		}
		return typed, nil
	case float64:
		if typed < 0 || typed > math.MaxInt64 || math.Trunc(typed) != typed {
			break
		}
		return int64(typed), nil
	case json.Number:
		parsed, err := strconv.ParseInt(string(typed), 10, 64)
		if err == nil && parsed >= 0 {
			return parsed, nil
		}
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		if err == nil && parsed >= 0 {
			return parsed, nil
		}
	}
	return 0, fmt.Errorf("%w: invalid worker credential generation", ErrConflict)
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}
