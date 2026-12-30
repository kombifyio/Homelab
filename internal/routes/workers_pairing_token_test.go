package routes

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
)

func TestResolveStorePairingTokenRejectsTenantMismatchWithoutDisclosure(t *testing.T) {
	rawToken, tokenHash, err := pairingtoken.Generate("tenant-1")
	if err != nil {
		t.Fatal(err)
	}
	store := &pairingLookupRecordingStore{result: activePairingToken("tenant-2", tokenHash)}
	event, recorder := workerRouteTestEvent(http.MethodPost, "/api/v1/workers/register", "")

	resolved, resolvedHash, resolveErr := (workerRouteHandlers{wst: store}).resolveStorePairingToken(event, rawToken)
	if resolveErr != nil || resolved != nil || resolvedHash != "" {
		t.Fatalf("resolve = %#v/%q, %v", resolved, resolvedHash, resolveErr)
	}
	if store.lookupTenant != "tenant-1" {
		t.Fatalf("lookup tenant = %q, want locator tenant-1", store.lookupTenant)
	}
	assertGenericPairingRejection(t, recorder.Code, recorder.Body.String())
}

func assertGenericPairingRejection(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusUnauthorized || !strings.Contains(body, "Invalid or expired token") {
		t.Fatalf("status/body = %d/%s, want generic 401", status, body)
	}
	if strings.Contains(body, "tenant-1") || strings.Contains(body, "tenant-2") {
		t.Fatalf("pairing rejection disclosed tenant identity: %s", body)
	}
}

func activePairingToken(tenantID, tokenHash string) *controlplane.PairingToken {
	expiresAt := time.Now().UTC().Add(time.Hour)
	return &controlplane.PairingToken{
		ID:             "pair-1",
		TenantID:       tenantID,
		OwnerSubjectID: "owner-1",
		TokenHash:      tokenHash,
		Status:         "active",
		ExpiresAt:      &expiresAt,
	}
}

type pairingLookupRecordingStore struct {
	controlplane.WorkerStore
	result       *controlplane.PairingToken
	err          error
	returnNil    bool
	lookupTenant string
	lookupHash   string
	lookupCalls  int
	claimCalls   int
}

func (s *pairingLookupRecordingStore) GetPairingTokenByHash(_ context.Context, tenantID, tokenHash string) (*controlplane.PairingToken, error) {
	s.lookupCalls++
	s.lookupTenant = tenantID
	s.lookupHash = tokenHash
	if s.err != nil {
		return nil, s.err
	}
	if s.returnNil {
		return nil, nil
	}
	if s.result == nil {
		return nil, controlplane.ErrNotFound
	}
	return s.result, nil
}

func (s *pairingLookupRecordingStore) ClaimPairingToken(_ context.Context, tenantID, tokenHash string, claimedAt time.Time) (*controlplane.PairingToken, error) {
	s.claimCalls++
	s.lookupTenant = tenantID
	s.lookupHash = tokenHash
	if s.err != nil {
		return nil, s.err
	}
	if s.returnNil {
		return nil, nil
	}
	if s.result == nil {
		return nil, controlplane.ErrNotFound
	}
	claimed := *s.result
	claimed.Status = "used"
	claimed.UsedAt = &claimedAt
	return &claimed, nil
}

var _ controlplane.WorkerStore = (*pairingLookupRecordingStore)(nil)
