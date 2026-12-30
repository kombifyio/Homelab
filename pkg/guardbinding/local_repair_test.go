package guardbinding

import (
	"testing"
	"time"
)

func localGrantFixture(t *testing.T, issued time.Time) (LocalRepairGrant, *Signer) {
	t.Helper()
	signer, err := DeriveWorkerSigner([]byte("local-repair-test-base"), "tenant-1", "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	grant := LocalRepairGrant{
		ContractVersion: LocalRepairContractVersion, PolicyID: "policy-1", PolicyVersion: 3,
		TenantID: "tenant-1", WorkerID: "worker-1", ServerID: "server-1", Generation: 2,
		Action: LocalRepairAction, Controls: []string{"firewall.default_inbound", "kernel.sysctl"},
		PolicyExpiresAt: issued.Add(24 * time.Hour), IssuedAt: issued,
		Bounds:  LocalRepairBounds{CooldownSeconds: 1800, MaxAttemptsPerDay: 3, BreakerFailures: 3, BreakerOpenSeconds: 21600},
		History: []LocalRepairRecord{},
	}
	if err := signer.SignLocalGrant(&grant); err != nil {
		t.Fatal(err)
	}
	return grant, signer
}

// Missing authority, a clock that disagrees with the control plane at receipt,
// a restart, a stepped clock and the end of the offline lifetime all leave the
// Guard observe-only.
func TestLocalGrantAdmissionIsBoundedAndObserveOnlyWithoutTrust(t *testing.T) {
	issued := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	grant, signer := localGrantFixture(t, issued)
	expect := Expectation{TenantID: "tenant-1", WorkerID: "worker-1", ServerID: "server-1", HighestGeneration: 2}
	mono := time.Hour
	held, denial := ReceiveLocalGrant(grant, signer.PublicKeys(), expect, issued.Add(time.Second), mono)
	if denial != nil {
		t.Fatalf("a valid grant was refused at receipt: %v", denial)
	}
	state := func(after time.Duration) EffectState {
		return EffectState{Expect: expect, Now: issued.Add(time.Second + after), Mono: mono + after}
	}
	if denial := held.Admit(state(5*time.Minute), []string{"firewall.default_inbound"}); denial != nil {
		t.Fatalf("a covered repair within the offline lifetime was refused: %v", denial)
	}

	var none *HeldLocalGrant
	if denial := none.Admit(state(time.Minute), []string{"firewall.default_inbound"}); denial == nil || denial.Code != CodeLocalAuthorityMissing {
		t.Fatalf("a Guard without a grant was not observe-only: %v", denial)
	}
	if _, denial := ReceiveLocalGrant(grant, signer.PublicKeys(), expect, issued.Add(10*time.Minute), mono); denial == nil || denial.Code != CodeRevalidationRequired {
		t.Fatalf("a grant was received on a clock that disagrees with the control plane: %v", denial)
	}
	if _, denial := ReceiveLocalGrant(grant, signer.PublicKeys(), Expectation{TenantID: "tenant-1", WorkerID: "worker-1", HighestGeneration: 3}, issued, mono); denial == nil || denial.Code != CodeStaleGeneration {
		t.Fatalf("a grant of an older generation was received: %v", denial)
	}
	cases := map[string]struct {
		state    EffectState
		controls []string
		code     string
	}{
		"control outside scope":   {state(time.Minute), []string{"ssh.password_authentication"}, CodeLocalScope},
		"offline lifetime spent":  {state(LocalOfflineLifetime), []string{"firewall.default_inbound"}, CodeAuthorityExpired},
		"restarted process clock": {EffectState{Expect: expect, Now: issued.Add(2 * time.Minute), Mono: time.Minute}, []string{"firewall.default_inbound"}, CodeRevalidationRequired},
		"wall clock set back":     {EffectState{Expect: expect, Now: issued.Add(-10 * time.Minute), Mono: mono + 2*time.Minute}, []string{"firewall.default_inbound"}, CodeRevalidationRequired},
		"revocation observed":     {EffectState{Expect: expect, Revoked: true, Now: issued.Add(time.Minute), Mono: mono + time.Minute}, []string{"firewall.default_inbound"}, CodeAuthorityRevoked},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if denial := held.Admit(tc.state, tc.controls); denial == nil || denial.Code != tc.code {
				t.Fatalf("want %s, got %v", tc.code, denial)
			}
		})
	}
}
