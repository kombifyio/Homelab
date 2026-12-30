package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/controlplane"

	"time"
)

// Tenant-isolation boundary (incident platform-5oo7ft, platform-liod5u): the
// shared fallback tenant `default` holds several persons' Guards. A rebind out
// of it offers only the selected person's own Guards, never names another
// person's worker, and never prints the subject the containment marker
// resolved.
type sharedTenantRebindStore struct {
	controlplane.WorkerTenantRebindStore
	controlplane.WorkerCredentialStore
	workers  map[string][]controlplane.Worker
	subjects []string
}

func (s *sharedTenantRebindStore) ListWorkersByTenant(_ context.Context, tenantID string) ([]controlplane.Worker, error) {
	return append([]controlplane.Worker(nil), s.workers[tenantID]...), nil
}

func (s *sharedTenantRebindStore) ManagedLeaseCustodyHeldBy(context.Context, string, string) (bool, error) {
	return false, nil
}

func (s *sharedTenantRebindStore) RetiredSharedTenantSubjects(context.Context, string) ([]string, error) {
	return s.subjects, nil
}

func sharedTenantWorker(id, owner string) controlplane.Worker {
	return controlplane.Worker{
		ID: id, TenantID: guardTenantRebindSharedTenant, OwnerSubjectID: owner, Approved: true, Status: "online",
		Capabilities: map[string]any{"server_id": "server-" + id},
		Resources: map[string]any{
			controlplane.WorkerCredentialTokenSHA256ResourceKey: strings.Repeat("a", 64),
			controlplane.WorkerCredentialGenerationResourceKey:  int64(1),
		},
	}
}

func TestGuardTenantRebindSharedTenantOffersOnlyTheRetiredPersonsGuards(t *testing.T) {
	const alice, bob = "auth0|alice-shared", "auth0|bob-shared"
	store := &sharedTenantRebindStore{
		workers: map[string][]controlplane.Worker{guardTenantRebindSharedTenant: {
			sharedTenantWorker("w-alice", alice), sharedTenantWorker("w-bob", bob), sharedTenantWorker("w-nobody", ""),
		}},
		subjects: []string{alice},
	}
	args, err := parseGuardTenantRebindArgs([]string{"stage", "--from", "default", "--retired-by-run", "48450004062"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var out bytes.Buffer
	if err := runGuardTenantRebindForRetired(context.Background(), args, store, []byte("test-worker-secret-0123456789abcdef"), time.Now().UTC(), &out); err != nil {
		t.Fatalf("stage: %v\n%s", err, out.String())
	}
	text := out.String()
	if !strings.Contains(text, "worker=w-alice") || !strings.Contains(text, "to=usr:retired-subject-1") ||
		!strings.Contains(text, "staged=1 skipped=0 other_owners_not_offered=2") {
		t.Fatalf("stage output:\n%s", text)
	}
	if strings.Contains(text, "w-bob") || strings.Contains(text, "w-nobody") || strings.Contains(text, alice) || strings.Contains(text, bob) {
		t.Fatalf("stage named another person's worker or a subject:\n%s", text)
	}

	// Any other legacy tenant keeps refusing a worker of another subject.
	store.workers["legacy-label"] = []controlplane.Worker{sharedTenantWorker("w-a", alice), sharedTenantWorker("w-b", bob)}
	store.workers["legacy-label"][0].TenantID, store.workers["legacy-label"][1].TenantID = "legacy-label", "legacy-label"
	labelled, err := parseGuardTenantRebindArgs([]string{"stage", "--from", "legacy-label", "--legacy-label", "legacy-label",
		"--to", "usr:" + alice, "--subject", alice}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parse labelled: %v", err)
	}
	if err := runGuardTenantRebindWith(context.Background(), labelled, store, []byte("test-worker-secret-0123456789abcdef"), time.Now().UTC(), &bytes.Buffer{}); err == nil {
		t.Fatal("a legacy tenant shared with another subject was offered")
	}

	// The marker mode derives every tenant itself.
	for _, bad := range [][]string{
		{"stage", "--from", "legacy-label", "--retired-by-run", "48450004062"},
		{"stage", "--from", "default", "--retired-by-run", "48450004062", "--subject", alice},
		{"stage", "--from", "default", "--retired-by-run", "not-a-run"},
	} {
		if _, err := parseGuardTenantRebindArgs(bad, &bytes.Buffer{}); err == nil {
			t.Fatalf("parse admitted %v", bad)
		}
	}
}
