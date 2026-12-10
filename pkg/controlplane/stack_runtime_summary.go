package controlplane

import (
	"log/slog"
	"strings"

	"github.com/kombifyio/homelab/pkg/secrets"
)

// runtimeSummaryForStorage is the runtime summary a stack row may hold. The
// orchestrator projects a job's whole result into it, and a provision result
// carries the plaintext node registration token (registration_token) the
// pairing step shows once. No consumer reads a secret from the stack
// projection, so plaintext secret strings are dropped at every depth before
// the write (platform-scsolm); expiries, presence flags, references and
// enc:v1 ciphertext stay.
func runtimeSummaryForStorage(tenantID, stackID string, summary map[string]any) map[string]any {
	if len(summary) == 0 {
		return summary
	}
	out, dropped := secrets.StripPlaintextSecretValues(summary)
	if len(dropped) > 0 {
		slog.Default().Info("stack_runtime_summary_secret_dropped",
			"tenant_id", tenantID, "stack_id", stackID,
			"dropped", len(dropped), "paths", strings.Join(dropped, ","))
	}
	return out
}

// runtimeSummaryForRead strips the same values from a row written before the
// write-side rule, so no reader receives them while the governed scrub of the
// stored rows is pending.
func runtimeSummaryForRead(summary map[string]any) map[string]any {
	if len(summary) == 0 {
		return summary
	}
	out, dropped := secrets.StripPlaintextSecretValues(summary)
	if len(dropped) == 0 {
		return summary
	}
	return out
}
