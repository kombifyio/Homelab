package controlplane

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/kombifyio/homelab/pkg/auth"
)

// JobRegistrationTokenResultField is the job result key that carries a
// one-time node registration token: a provision result and the add-server
// pairing result (internal/routes/trust) hold it so the wizard can show and
// reuse it. It is sealed at rest (platform-scsolm): every jobs.result_json
// write stores the enc:v1 envelope (pkg/auth, HOMELAB_ENCRYPTION_KEY), and
// the job row decoder opens it, so callers keep reading the plain token.
const JobRegistrationTokenResultField = "registration_token"

// marshalJobResult is marshalObject for a jobs.result_json write or patch:
// a plaintext registration token is sealed first. Without a key the write
// fails closed; an already sealed value is kept as it is.
func marshalJobResult(result map[string]any) ([]byte, error) {
	token, ok := result[JobRegistrationTokenResultField].(string)
	if !ok || strings.TrimSpace(token) == "" || auth.IsEncrypted(token) {
		return marshalObject(result)
	}
	sealed, err := auth.EncryptIfNeeded(auth.GetEncryptor(), token)
	if err != nil {
		return nil, fmt.Errorf("seal job registration token: %w", err)
	}
	copied := make(map[string]any, len(result))
	for key, value := range result {
		copied[key] = value
	}
	copied[JobRegistrationTokenResultField] = sealed
	return marshalObject(copied)
}

// openJobResult opens a sealed registration token of a decoded job result in
// place. Every decode of jobs.result_json calls it. A token that cannot be
// opened (no key, wrong key) is removed rather than handed out as
// ciphertext; the wizard then issues a new one.
func openJobResult(jobID string, result map[string]any) {
	openJobResultToken(jobID, result, false)
}

// openJobResultForRewrite is openJobResult for a decode whose result is
// written back through marshalJobResult: a token that cannot be opened keeps
// its sealed value, which marshalJobResult stores unchanged, so a rewrite
// neither drops it nor seals ciphertext again.
func openJobResultForRewrite(jobID string, result map[string]any) {
	openJobResultToken(jobID, result, true)
}

func openJobResultToken(jobID string, result map[string]any, keepUnreadable bool) {
	token, ok := result[JobRegistrationTokenResultField].(string)
	if !ok || !auth.IsEncrypted(token) {
		return
	}
	plain, err := auth.DecryptIfNeeded(auth.GetEncryptor(), token)
	if err != nil {
		slog.Default().Warn("job_registration_token_unreadable", "job_id", jobID, "error", err.Error())
		if !keepUnreadable {
			delete(result, JobRegistrationTokenResultField)
		}
		return
	}
	result[JobRegistrationTokenResultField] = plain
}
