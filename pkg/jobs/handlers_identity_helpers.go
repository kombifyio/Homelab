package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
)

// Field names reported by missingStackKitIdentityHandoffFields.
const (
	identityHandoffOwnerField    = "identity.owner.username"
	identityHandoffLoginField    = "login_gateway.url"
	identityHandoffRecoveryField = "identity.recovery.bundle_ref|passphrase_hash_present"
)

// missingStackKitIdentityHandoffFields reports which required handoff fields
// are absent from a StackKit verify/rollout response. The contract is:
//   - identity.owner.username (or .user / .login)
//   - login_gateway.url (or .login_url)
//   - identity.recovery.bundle_ref OR identity.recovery.passphrase_hash_present
//
// Returns an empty slice when the handoff is complete.
func missingStackKitIdentityHandoffFields(outputs map[string]interface{}) []string {
	missing := []string{}

	identity := mapFromInterface(outputs["identity"])
	owner := mapFromInterface(identity["owner"])
	if firstNonEmpty(
		stringFromInterface(owner["username"]),
		stringFromInterface(owner["user"]),
		stringFromInterface(owner["login"]),
	) == "" {
		missing = append(missing, identityHandoffOwnerField)
	}

	loginGateway := mapFromInterface(outputs["login_gateway"])
	if loginGateway == nil {
		loginGateway = mapFromInterface(outputs["loginGateway"])
	}
	if loginGateway == nil {
		loginGateway = mapFromInterface(outputs["login"])
	}
	if firstNonEmpty(
		stringFromInterface(loginGateway["url"]),
		stringFromInterface(loginGateway["login_url"]),
		stringFromInterface(loginGateway["loginUrl"]),
	) == "" {
		missing = append(missing, identityHandoffLoginField)
	}

	recovery := mapFromInterface(identity["recovery"])
	if recovery == nil {
		recovery = mapFromInterface(outputs["recovery"])
	}
	if recovery == nil {
		recovery = mapFromInterface(outputs["recovery_bundle"])
	}
	bundleRef := firstNonEmpty(
		stringFromInterface(recovery["bundle_ref"]),
		stringFromInterface(recovery["bundleRef"]),
		stringFromInterface(recovery["recovery_bundle_ref"]),
		stringFromInterface(recovery["secret_ref"]),
		stringFromInterface(recovery["machine_secret_ref"]),
	)
	hashPresent := boolFromInterface(recovery["passphrase_hash_present"]) ||
		boolFromInterface(recovery["passphraseHashPresent"])
	if bundleRef == "" && !hashPresent {
		missing = append(missing, identityHandoffRecoveryField)
	}

	return missing
}

func mapFromInterface(value interface{}) map[string]interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		return typed
	case map[interface{}]interface{}:
		out := make(map[string]interface{}, len(typed))
		for key, item := range typed {
			if str, ok := key.(string); ok {
				out[str] = item
			}
		}
		return out
	default:
		return map[string]interface{}{}
	}
}

func stringFromInterface(value interface{}) string {
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func boolFromInterface(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		}
	}
	return false
}

func int32FromInterface(value interface{}) int32 {
	switch v := value.(type) {
	case int32:
		return v
	case int:
		return clampInt64ToInt32(int64(v))
	case int64:
		return clampInt64ToInt32(v)
	case float64:
		return int32(v)
	case json.Number:
		n, _ := v.Int64()
		return clampInt64ToInt32(n)
	}
	return 0
}

func clampInt64ToInt32(value int64) int32 {
	if value > math.MaxInt32 {
		return math.MaxInt32
	}
	if value < math.MinInt32 {
		return math.MinInt32
	}
	// #nosec G115 -- value is clamped to the signed 32-bit range above.
	return int32(value)
}

func runRuntimeAction(ctx context.Context, runner RuntimeActionRunner, req RuntimeActionRequest) (map[string]interface{}, error) {
	if runner == nil {
		return nil, fmt.Errorf("runtime action %s is not configured", req.Action)
	}
	if withResult, ok := runner.(RuntimeActionResultRunner); ok {
		return withResult.RunWithResult(ctx, req)
	}
	if err := runner.Run(ctx, req); err != nil {
		return nil, err
	}
	return nil, nil
}

//nolint:goconst // Runtime action response keys mirror the shared runtimeaction wire contract.
func runtimeActionProof(action string, result map[string]interface{}, defaultStatus string) map[string]interface{} {
	proof := map[string]interface{}{
		"action": action,
		"status": firstNonEmpty(resultString(result, "status"), defaultStatus),
	}
	for _, key := range []string{
		"mode", stackIDField, "stack_name", "stackkit", "tenant_id", "owner_id", "tofu_dir", "unified_path",
		"simulation_id", "deployment_id", "preview_url", "expires_at",
		"stackkit_instance_id", "plan_hash", "snapshot_anchor_id", "backup_operation_id", "retention_mode",
		"restore_result_id", "restore_operation_id", "verified_at",
	} {
		if value := resultString(result, key); value != "" {
			proof[key] = value
		}
	}
	for _, key := range []string{"node_ids", "install_command_release"} {
		if value, ok := result[key]; ok && value != nil {
			proof[key] = value
		}
	}
	if checks, ok := result["checks"]; ok && checks != nil {
		proof["checks"] = checks
	}
	if apply := sanitizedStackKitApplySummary(result); len(apply) > 0 {
		proof["apply"] = apply
	}
	if outcomes := sanitizedStackKitApplyOutcomes(result); len(outcomes) > 0 {
		proof["outcomes"] = outcomes
	}
	if observation := sanitizedRuntimeObservation(result); len(observation) > 0 {
		proof["observation"] = observation
	}
	if observations := sanitizedRuntimeObservations(result); len(observations) > 0 {
		proof["observations"] = observations
	}
	return proof
}

func runtimeActionProofStatus(proof map[string]interface{}) string {
	if proof == nil {
		return ""
	}
	return resultString(proof, "status")
}

func runtimeActionStatusCountsAsVerified(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case string(runtimeaction.StatusVerified), string(runtimeaction.StatusApplied), string(runtimeaction.StatusReady), string(runtimeaction.StatusCompletedDegraded):
		return true
	default:
		return false
	}
}

func runtimeActionStatusAllowed(status string, allowed ...string) bool {
	normalized := strings.ToLower(strings.TrimSpace(status))
	for _, value := range allowed {
		if normalized == strings.ToLower(strings.TrimSpace(value)) {
			return true
		}
	}
	return false
}
