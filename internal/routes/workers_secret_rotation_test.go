package routes

import (
	"errors"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/workerauth"
)

func TestGuardAccessTokenRejectsServiceSecretRotation(t *testing.T) {
	t.Setenv("HOMELAB_WORKER_AGENT_TOKEN_SECRET", "dedicated-secret")
	t.Setenv("HOMELAB_WORKER_TOKEN_SECRET", "")
	t.Setenv("HOMELAB_WORKER_SECRET_STRICT", "")
	t.Setenv("SERVICE_AUTH_SECRET", "primary-secret")
	t.Setenv("SERVICE_AUTH_SECRET_NEXT", "next-secret")
	h := workerRouteHandlers{credentialSecret: workerauth.SecretFromEnv()}
	now := time.Now().UTC()
	claims := guardidentity.AccessClaims{TenantID: "tenant-1", WorkerID: "worker-1", JKT: "jkt-1"}
	mint := func(base string) string {
		token, _, err := guardidentity.IssueAccessToken(workerauth.PurposeKey([]byte(base), guardAccessPurpose), claims, now)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}

	if _, err := h.verifyGuardAccessToken(mint("dedicated-secret"), now); err != nil {
		t.Fatalf("dedicated token: %v", err)
	}
	for _, base := range []string{"primary-secret", "next-secret"} {
		_, err := h.verifyGuardAccessToken(mint(base), now)
		var denied *guardidentity.Error
		if !errors.As(err, &denied) || denied.Code != guardidentity.CodeProofInvalid {
			t.Fatalf("service secret token = %v, want %s", err, guardidentity.CodeProofInvalid)
		}
	}
}
