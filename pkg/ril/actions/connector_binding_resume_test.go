package actions

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
)

func TestManagedRestartKeepsOneExecutionAcrossRedelivery(t *testing.T) {
	signal := ManagedSignalPrefix + "0123456789abcdef0123456789abcdef"
	now := time.Now().UTC()
	first := ManagedRestartExecution("home", "owner", signal, now)
	retry := ManagedRestartExecution("home", "owner", signal, now.Add(time.Minute))
	next := ManagedRestartExecution("home", "owner", ManagedSignalPrefix+"abcdef0123456789abcdef0123456789", now)
	if !IsManagedRestart(first.CardID) || first.ConnectorProjection != nil || first.CardID != retry.CardID ||
		first.TraceID != retry.TraceID || first.ExecutionID != retry.ExecutionID || first.IdempotencyKey != retry.IdempotencyKey ||
		first.TraceID == next.TraceID || first.ExecutionID == next.ExecutionID || first.IdempotencyKey == next.IdempotencyKey {
		t.Fatal("automatic restart lost its episode or gained a delegated binding")
	}
}

// A hosted person's own tenant is `usr:<identity provider subject>`. Admission
// validates the request it builds itself, so a refused tenant identity stops
// every governed action of that person after the Gateway issued its lease.
func TestGovernedRequestAdmitsHostedTenantIdentities(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) string { return now.Add(offset).Format(time.RFC3339Nano) }
	digest := "sha256:" + strings.Repeat("a", 64)
	request := rilaction.Request{
		APIVersion: rilaction.APIVersionV1Alpha1, ActionCardID: "job-stackkit-service-1", ExecutionID: "exec-stackkit-service-1",
		TraceID: "trace-stackkit-service-1", StackID: "stack-1", IdempotencyKey: "idem-stackkit-service-1", Nonce: "nonce-0123456789abcdef",
		Primitive:        rilaction.PrimitiveBinding{ID: "restart-service", ContractHash: digest, OperationClass: "runtime-service-action"},
		ResolvedPlanHash: digest,
		Approval:         rilaction.ApprovalBinding{ReceiptRef: "approval:rcp-1", ReceiptHash: digest, Decision: "approved", Class: rilaction.ApprovalClassAgentEquipment, ApprovedAt: at(-time.Second), ValidUntil: at(10 * time.Minute)},
		Grant:            rilaction.GrantBinding{BindingRef: "grant:lease-1", BindingHash: digest, Audience: "stackkits", Scopes: []string{"stackkit-service-restart"}, GrantedAt: at(-time.Second), ValidUntil: at(10 * time.Minute)},
		Target:           rilaction.TargetBinding{Scope: rilaction.TargetScopeRuntimeInstance, SiteRef: "server_1", NodeRef: "main", RuntimeInstanceRef: "worker-1", ExecutionChannelRef: "worker-1"},
		Inputs:           []rilaction.Input{{ID: "runtime-instance-ref", Type: rilaction.InputTypeOpaqueReference, OpaqueRef: "object:service/jellyfin"}},
		EvidenceSinkRef:  "evidence:service-action/" + strings.Repeat("a", 64), IssuedAt: at(0), ValidUntil: at(5 * time.Minute),
	}
	for tenant, admitted := range map[string]bool{
		"usr:auth0|fixture": true, "usr:google-oauth2|1234567890": true, "org_fixture": true, "home": true,
		"": false, "|fixture": false, "usr:auth0 fixture": false, "usr:auth0|fixture\n": false, "https://tenant": false,
		"t" + strings.Repeat("a", 256): false,
	} {
		request.TenantID = tenant
		if err := rilaction.ValidateRequestAt(request, now); (err == nil) != admitted {
			t.Errorf("tenant %q: admitted=%t, want %t: %v", tenant, err == nil, admitted, err)
		}
	}
}

// The fixed value is Gateway's independently computed binding projection for
// this test vector; every changed input must fail before workflow resume.
func TestConnectorBindingFencesVerifyResume(t *testing.T) {
	const digest = "sha256:e3f89c4a800425b4dbb857014abfd74ab3c2afa1acd28de36d9c9ae6239a84d5"
	projection := ConnectorBindingProjection{GrantID: "grant-1", BindingID: "binding-1", BindingHash: digest, ConnectorID: "connector-1", BindingScope: "action-card", ResourceID: "card", ServerID: "server", Scopes: []string{"scope:read"}, Status: "active"}
	card := &GovernedCard{ID: "card", ServerID: "server", Template: ActionTemplate{ConnectorBinding: &ConnectorBindingExpectation{BindingID: "binding-1", BindingHash: digest}}}
	input := BeginExecution{TenantID: "tenant", OwnerSubjectID: "owner", ConnectorProjection: &projection}
	if err := validateConnectorBinding(card, input); err != nil {
		t.Fatalf("valid existing binding refused: %v", err)
	}
	cases := []struct {
		name   string
		change func(*BeginExecution)
	}{
		{"missing", func(x *BeginExecution) { x.ConnectorProjection = nil }},
		{"changed grant", func(x *BeginExecution) {
			p := *x.ConnectorProjection
			p.GrantID = "grant-2"
			x.ConnectorProjection = &p
		}},
		{"changed connector", func(x *BeginExecution) {
			p := *x.ConnectorProjection
			p.ConnectorID = "connector-2"
			x.ConnectorProjection = &p
		}},
		{"changed tenant", func(x *BeginExecution) { x.TenantID = "other" }},
		{"revoked", func(x *BeginExecution) { p := *x.ConnectorProjection; p.Status = "revoked"; x.ConnectorProjection = &p }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := input
			tc.change(&x)
			if err := validateConnectorBinding(card, x); !errors.Is(err, ErrConnectorBindingRequired) {
				t.Fatalf("changed projection was admitted: %v", err)
			}
		})
	}
}

// selfHealTestCard is the card the authority's read path hands to a caller:
// one governed template on one server, stamped exactly as scanGovernedCard
// stamps it.
func selfHealTestCard(primitive string) GovernedCard {
	card := GovernedCard{
		ID: "card-1", ServerID: "server-1", Status: "awaiting_approval", CardRevision: 1,
		Template:  ActionTemplate{StackID: "stack-1", Primitive: rilaction.PrimitiveBinding{ID: primitive}},
		CreatedAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
	}
	card.stampSelfHealPolicy()
	return card
}

// The published open-default sets are the StackKits repair policy
// (kombify-StackKits internal/diagnose/repair_policy.go, D-2026-12-11-02 Rules
// 6 and 7). A drift here would let the projection admit a repair the node
// refuses, or refuse one the agent may self-heal.
func TestSelfHealActionSetsMatchRepairPolicy(t *testing.T) {
	wantOpenDefault := []string{"restart-service", "reconcile-compose", "reload-router", "renew-tls", "retry-appsetup", "reconcile-coolify-proxy", "gc-dangling-images"}
	if got := OpenDefaultSelfHealActions(); !slices.Equal(got, wantOpenDefault) {
		t.Fatalf("open default set is %v, want %v", got, wantOpenDefault)
	}
	wantGuarded := []string{"wipe-volume", "clear-active-lease", "rotate-app-key", "restore-over-live", "widen-ingress", "bind-new-public-domain", "delete-resource"}
	if got := GuardedSelfHealActions(); !slices.Equal(got, wantGuarded) {
		t.Fatalf("guarded set is %v, want %v", got, wantGuarded)
	}
}

// A card is open default only when its primitive is an exact member of the
// closed reversible set, it binds no connector and carries no delegated grant,
// and its approval record is not a high-stakes ceremony. Everything else waits
// for a person, so an unrecognized or destructive repair can never self-heal.
func TestOpenDefaultSelfHealPolicyVerdicts(t *testing.T) {
	grant := &rilaction.GrantBinding{BindingRef: "binding-1", BindingHash: "sha256:e3f89c4a800425b4dbb857014abfd74ab3c2afa1acd28de36d9c9ae6239a84d5", Audience: "stackkits", Scopes: []string{"stackkit-service-restart"}, GrantedAt: "2026-12-11T09:00:00Z", ValidUntil: "2026-12-11T10:00:00Z"}
	cases := []struct {
		name    string
		card    func() GovernedCard
		allowed bool
		reasons string
	}{
		{"gc dangling images", func() GovernedCard { return selfHealTestCard("gc-dangling-images") }, true, SelfHealReasonOpenDefaultReversible},
		{"restart service", func() GovernedCard { return selfHealTestCard("restart-service") }, true, SelfHealReasonOpenDefaultReversible},
		{"reconcile coolify proxy", func() GovernedCard { return selfHealTestCard("reconcile-coolify-proxy") }, true, SelfHealReasonOpenDefaultReversible},
		{"guarded wipe volume", func() GovernedCard { return selfHealTestCard("wipe-volume") }, false, SelfHealReasonGuardedAction},
		{"guarded rotate app key", func() GovernedCard { return selfHealTestCard("rotate-app-key") }, false, SelfHealReasonGuardedAction},
		{"unknown primitive", func() GovernedCard { return selfHealTestCard("apply-stackkit-change") }, false, SelfHealReasonUnknownAction},
		{"empty primitive", func() GovernedCard { return selfHealTestCard("") }, false, SelfHealReasonUnknownAction},
		{"connector bound", func() GovernedCard {
			card := selfHealTestCard("gc-dangling-images")
			card.Template.ConnectorBinding = &ConnectorBindingExpectation{BindingID: "binding-1", BindingHash: "sha256:e3f89c4a800425b4dbb857014abfd74ab3c2afa1acd28de36d9c9ae6239a84d5"}
			card.stampSelfHealPolicy()
			return card
		}, false, SelfHealReasonConnectorBound},
		{"delegated grant", func() GovernedCard {
			card := selfHealTestCard("restart-service")
			card.Template.Grant = grant
			card.stampSelfHealPolicy()
			return card
		}, false, SelfHealReasonDelegatedGrant},
		{"break glass approval", func() GovernedCard {
			card := selfHealTestCard("gc-dangling-images")
			card.Approval = &ApprovalRecord{ReceiptRef: "approval:card-1", ReceiptHash: "sha256:0", ActorSubjectID: "owner-1", Class: rilaction.ApprovalClassBreakGlass, AuditCorrelation: "audit-1"}
			card.stampSelfHealPolicy()
			return card
		}, false, SelfHealReasonHighStakesApproval},
		{"owner step-up approval keeps the verdict", func() GovernedCard {
			card := selfHealTestCard("gc-dangling-images")
			card.Approval = &ApprovalRecord{ReceiptRef: "approval:card-1", ReceiptHash: "sha256:0", ActorSubjectID: "owner-1", Class: rilaction.ApprovalClassOwnerStepUp, AuditCorrelation: "audit-1"}
			card.stampSelfHealPolicy()
			return card
		}, true, SelfHealReasonOpenDefaultReversible},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			card := tc.card()
			policy := EvaluateOpenDefaultSelfHealPolicy(&card)
			if policy.OpenDefaultAllowed != tc.allowed {
				t.Fatalf("open_default_allowed is %v, want %v (reason %q)", policy.OpenDefaultAllowed, tc.allowed, policy.Reason)
			}
			if policy.RequiresHumanApproval == tc.allowed {
				t.Fatalf("requires_human_approval is %v for a card whose open_default_allowed is %v", policy.RequiresHumanApproval, policy.OpenDefaultAllowed)
			}
			if policy.Reason != tc.reasons {
				t.Fatalf("reason is %q, want %q", policy.Reason, tc.reasons)
			}
			// The published fields carry exactly the evaluator's verdict.
			if card.OpenDefaultAllowed != policy.OpenDefaultAllowed || card.RequiresHumanApproval != policy.RequiresHumanApproval {
				t.Fatalf("stamped verdict %v/%v differs from the evaluated %v/%v", card.OpenDefaultAllowed, card.RequiresHumanApproval, policy.OpenDefaultAllowed, policy.RequiresHumanApproval)
			}
		})
	}
}

// A nil card is never an open default: the fail-closed verdict is the zero
// value callers fall back to.
func TestOpenDefaultSelfHealPolicyRefusesNilCard(t *testing.T) {
	policy := EvaluateOpenDefaultSelfHealPolicy(nil)
	if policy.OpenDefaultAllowed || !policy.RequiresHumanApproval || policy.Reason != SelfHealReasonUnknownAction {
		t.Fatalf("nil card produced %+v", policy)
	}
}

// The two fields the AI Platform reads are published on every card, beside the
// revision and the timestamp that date them, and they are derived rather than
// stored: a card built claiming an open default publishes a refusal and a
// guarded card cannot publish one at all.
func TestGovernedCardJSONPublishesSelfHealPolicy(t *testing.T) {
	published := func(t *testing.T, card GovernedCard) map[string]any {
		t.Helper()
		raw, err := json.Marshal(card)
		if err != nil {
			t.Fatalf("marshal card: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode card: %v", err)
		}
		return out
	}

	openDefault := published(t, selfHealTestCard("gc-dangling-images"))
	if allowed, ok := openDefault["open_default_allowed"].(bool); !ok || !allowed {
		t.Fatalf("open_default_allowed is %#v, want true", openDefault["open_default_allowed"])
	}
	if requires, ok := openDefault["requires_human_approval"].(bool); !ok || requires {
		t.Fatalf("requires_human_approval is %#v, want false", openDefault["requires_human_approval"])
	}
	if revision, ok := openDefault["card_revision"].(float64); !ok || revision < 1 {
		t.Fatalf("card_revision is %#v, want a revision of at least 1", openDefault["card_revision"])
	}
	if updatedAt, ok := openDefault["updated_at"].(string); !ok || updatedAt == "" {
		t.Fatalf("updated_at is %#v, want a timestamp", openDefault["updated_at"])
	}

	for _, primitive := range []string{"wipe-volume", "rotate-app-key", "unknown-repair"} {
		guarded := published(t, selfHealTestCard(primitive))
		if allowed, ok := guarded["open_default_allowed"].(bool); !ok || allowed {
			t.Fatalf("%s published open_default_allowed %#v, want false", primitive, guarded["open_default_allowed"])
		}
		if requires, ok := guarded["requires_human_approval"].(bool); !ok || !requires {
			t.Fatalf("%s published requires_human_approval %#v, want true", primitive, guarded["requires_human_approval"])
		}
	}

	// A card that arrives claiming the open default keeps nothing it claimed.
	lie := selfHealTestCard("wipe-volume")
	lie.OpenDefaultAllowed, lie.RequiresHumanApproval = true, false
	lie.stampSelfHealPolicy()
	corrected := published(t, lie)
	if allowed, _ := corrected["open_default_allowed"].(bool); allowed {
		t.Fatalf("a guarded card published the open default it claimed: %#v", corrected["open_default_allowed"])
	}
	if requires, _ := corrected["requires_human_approval"].(bool); !requires {
		t.Fatalf("a guarded card published requires_human_approval %#v, want true", corrected["requires_human_approval"])
	}
}

// A read-side verdict can become stale while the Gateway issues a Decision.
// The current row must still allow the exact native action at first use.
func TestNativeRestartLockedDecision(t *testing.T) {
	observed := selfHealTestCard("restart-service")
	if err := validateNativeRestart(&observed, &observed, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*GovernedCard)
		want   error
	}{
		{"new revision", func(c *GovernedCard) { c.CardRevision++ }, ErrCardConflict},
		{"missing revision", func(c *GovernedCard) { c.CardRevision = 0 }, ErrCardConflict},
		{"new server", func(c *GovernedCard) { c.ServerID = "server-2" }, ErrCardConflict},
		{"changed primitive", func(c *GovernedCard) { c.Template.Primitive.ID = "start-service" }, ErrCardConflict},
		{"now bound", func(c *GovernedCard) { c.Template.ConnectorBinding = &ConnectorBindingExpectation{} }, ErrCardConflict},
		{"now delegated", func(c *GovernedCard) { c.Template.Grant = &rilaction.GrantBinding{} }, ErrApprovalRequired},
		{"withdrawn", func(c *GovernedCard) { c.Status = "denied" }, ErrApprovalRequired},
		{"break glass", func(c *GovernedCard) { c.Approval = &ApprovalRecord{Class: rilaction.ApprovalClassBreakGlass} }, ErrApprovalRequired},
		{"owner answered", func(c *GovernedCard) { c.Approval = &ApprovalRecord{Class: rilaction.ApprovalClassOwnerStepUp} }, ErrApprovalRequired},
		{"already answered", func(c *GovernedCard) { c.Approval = &ApprovalRecord{Class: rilaction.ApprovalClassAgentEquipment} }, ErrApprovalRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locked := observed
			tc.change(&locked)
			if err := validateNativeRestart(&locked, &observed, nil); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	connector := observed
	connector.Template.ConnectorBinding = &ConnectorBindingExpectation{}
	if err := validateNativeRestart(&observed, &connector, nil); !errors.Is(err, ErrCardConflict) {
		t.Fatalf("dropped connector binding admitted: %v", err)
	}
	other := selfHealTestCard("start-service")
	for _, c := range []*GovernedCard{&connector, &other} {
		if err := validateNativeRestart(c, c, nil); err != nil {
			t.Fatalf("applied native restart policy to a separate decision path: %v", err)
		}
	}
	const raw = `{"effect":{"cardRevision":7}}`
	if !proposalMatchesRevision(raw, 7) || proposalMatchesRevision(raw, 8) ||
		proposalMatchesRevision("{}", 0) || proposalMatchesRevision(`{"effect":{"cardRevision":"7"}}`, 7) {
		t.Fatal("a proposal must name the exact positive revision of the locked card")
	}
}

func frozenNativeRestart() (GovernedCard, rilaction.Request) {
	const digest = "sha256:e3f89c4a800425b4dbb857014abfd74ab3c2afa1acd28de36d9c9ae6239a84d5"
	c := selfHealTestCard("restart-service")
	c.TenantID, c.OwnerSubjectID, c.Status = "tenant-1", "owner-1", "executing"
	c.ExecutionID, c.TraceID, c.IdempotencyKey = "execution-1", "trace-1", "retry-identity-0001"
	c.Template.Primitive.ContractHash, c.Template.Primitive.OperationClass = digest, "runtime-service-action"
	c.Template.Target = rilaction.TargetBinding{Scope: rilaction.TargetScopeRuntimeInstance, SiteRef: c.ServerID, NodeRef: "node-1", RuntimeInstanceRef: "worker-1", ExecutionChannelRef: "worker-1"}
	c.Template.Inputs = []rilaction.Input{{ID: "runtime-instance-ref", Type: rilaction.InputTypeOpaqueReference, OpaqueRef: "object:service/music"}}
	c.Template.ResolvedPlanHash, c.Template.EvidenceSinkRef = digest, "evidence:card-1"
	c.Approval = &ApprovalRecord{
		ReceiptRef: "approval:receipt-1", ReceiptHash: digest, Class: rilaction.ApprovalClassAgentEquipment,
		ActorSubjectID: "equipment:stackkit-service-restart", AuditCorrelation: "decision-1",
		ApprovedAt: c.CreatedAt, ValidUntil: c.CreatedAt.Add(time.Minute),
	}
	b := c.Approval.binding()
	return c, rilaction.Request{
		APIVersion: rilaction.APIVersionV1Alpha1, ActionCardID: c.ID, TenantID: c.TenantID, StackID: c.Template.StackID,
		ExecutionID: c.ExecutionID, TraceID: c.TraceID, IdempotencyKey: c.IdempotencyKey, Nonce: "nonce-restart-0001",
		Primitive: c.Template.Primitive, Target: c.Template.Target, Inputs: slices.Clone(c.Template.Inputs),
		ResolvedPlanHash: c.Template.ResolvedPlanHash, EvidenceSinkRef: c.Template.EvidenceSinkRef,
		Approval: b, IssuedAt: b.ApprovedAt, ValidUntil: b.ValidUntil,
		Grant: rilaction.GrantBinding{BindingRef: "grant:lease-1", BindingHash: digest, Audience: "stackkits",
			Scopes: []string{"stackkit-service-restart"}, GrantedAt: b.ApprovedAt, ValidUntil: b.ValidUntil},
	}
}

func TestNativeRestartFrozenExecution(t *testing.T) {
	observed, request := frozenNativeRestart()
	if err := rilaction.ValidateRequestShape(request); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"executing", "verifying"} {
		c := observed
		c.Status = status
		if err := validateNativeRestart(&c, &observed, &request); err != nil {
			t.Fatalf("original %s execution refused: %v", status, err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*GovernedCard, *rilaction.Request)
	}{
		{"missing approval", func(c *GovernedCard, _ *rilaction.Request) { c.Approval = nil }},
		{"changed receipt", func(c *GovernedCard, _ *rilaction.Request) { c.Approval.ReceiptRef = "approval:other" }},
		{"changed policy", func(c *GovernedCard, _ *rilaction.Request) { c.Approval.ActorSubjectID = "equipment:other" }},
		{"break glass", func(c *GovernedCard, _ *rilaction.Request) { c.Approval.Class = rilaction.ApprovalClassBreakGlass }},
		{"missing decision", func(c *GovernedCard, _ *rilaction.Request) { c.Approval.AuditCorrelation = "" }},
		{"replaced decision", func(c *GovernedCard, _ *rilaction.Request) { c.Approval.AuditCorrelation = "decision-2" }},
		{"changed scope", func(_ *GovernedCard, r *rilaction.Request) { r.Grant.Scopes[0] = "stackkit-service-start" }},
		{"changed service", func(_ *GovernedCard, r *rilaction.Request) { r.Inputs[0].OpaqueRef = "object:service/photos" }},
		{"changed trace", func(_ *GovernedCard, r *rilaction.Request) { r.TraceID = "trace-2" }},
		{"missing nonce", func(_ *GovernedCard, r *rilaction.Request) { r.Nonce = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locked, r := frozenNativeRestart()
			tc.change(&locked, &r)
			if err := validateNativeRestart(&locked, &observed, &r); err == nil {
				t.Fatal("changed execution resumed")
			}
		})
	}
}

func TestRestartReceiptAuthorityAndReadback(t *testing.T) {
	c, r := frozenNativeRestart()
	completed := c.CreatedAt.Add(10 * time.Second)
	now := completed.Add(10 * time.Second)
	c.Status, c.CompletedAt = "completed", &completed
	c.ExecutionAdmission = &ExecutionAdmission{ServerGeneration: 1, InventoryRevision: 3}
	digest, err := rilaction.ComputeRequestDigest(r)
	if err != nil {
		t.Fatal(err)
	}
	id, err := rilaction.ComputeEvidenceID(digest, "executor-1")
	if err != nil {
		t.Fatal(err)
	}
	target, err := rilaction.TargetReference(r)
	if err != nil {
		t.Fatal(err)
	}
	c.Evidence = &rilaction.Evidence{
		APIVersion: rilaction.EvidenceAPIVersionV1, EvidenceID: id, ExecutorRef: "executor-1", RequestDigest: digest,
		TenantID: c.TenantID, StackID: r.StackID, ActionCardID: c.ID, ExecutionID: c.ExecutionID, TraceID: c.TraceID,
		EvidenceSinkRef: r.EvidenceSinkRef, TargetRef: target, PrimitiveID: r.Primitive.ID, PrimitiveContractHash: r.Primitive.ContractHash,
		ResolvedPlanHash: r.ResolvedPlanHash, Status: "succeeded", SummaryCodes: []string{"restart-complete"},
		EvaluatedAt: completed.Format(time.RFC3339Nano), ProtectedDiagnosticRef: "diagnostic:private",
		Recovery:     rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"},
		Verification: rilaction.VerificationEvidence{Kind: "restart", Status: "passed", Checks: []rilaction.VerificationCheck{{ID: "service", Status: "passed"}}},
	}
	if err := rilaction.ValidateEvidenceForRequest(r, *c.Evidence); err != nil {
		t.Fatal(err)
	}
	server := controlplane.ServerRuntime{ID: c.ServerID, TenantID: c.TenantID, OwnerSubjectID: c.OwnerSubjectID, StackID: r.StackID, WorkerID: "worker-1",
		ConnectionState: "connected", DesiredState: "running", LifecycleState: "active", Generation: 1, InventoryRevision: 4, LastHeartbeatAt: &now}
	row := controlplane.ServiceRuntime{ID: "service-1", ServerID: c.ServerID, TenantID: c.TenantID, StackID: r.StackID, ServiceKey: "music",
		ManagementState: "managed", DesiredState: "running", ObservedState: "running", HealthState: "healthy", ObservedAt: &now,
		Source: "stackkits-inventory", Metadata: map[string]any{"inventory_revision": int64(4)}}
	read := func(card GovernedCard, observation controlplane.ServiceRuntime, superseded bool) *ServiceRepair {
		return repairResult(&card, &r, ServiceObservation{Server: &server, Service: observation}, true, superseded, now)
	}
	t.Run("fresh probe and redacted exact replay", func(t *testing.T) {
		first, retry := read(c, row, false), read(c, row, false)
		if first == nil || first.Outcome != "verified" || first.Probe != "healthy" || first.ActionCardID != c.ID ||
			first.Reason != "guard_unhealthy" || first.Change != "restart-service" || *first != *retry {
			t.Fatalf("invalid result %+v", first)
		}
		raw, err := json.Marshal(first)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{c.TenantID, c.OwnerSubjectID, c.TraceID, c.Evidence.ProtectedDiagnosticRef, c.Approval.ReceiptRef, c.Approval.ReceiptHash, c.Approval.AuditCorrelation, r.Grant.BindingRef, r.Nonce, c.IdempotencyKey} {
			if strings.Contains(string(raw), private) {
				t.Fatal("private authority escaped")
			}
		}
	})
	t.Run("stale completion cannot consume the permission", func(t *testing.T) {
		stale := *c.Evidence
		stale.ActionCardID = "previous"
		if validRestartEvidence(&r, &stale, completed) {
			t.Fatal("accepted another request's completion")
		}
		changed := c
		changed.Evidence = &stale
		if result := read(changed, row, false); result.Change != "unconfirmed" || result.NextStep != "read_action_card" {
			t.Fatal(result)
		}
	})
	t.Run("completion cannot precede execution evidence", func(t *testing.T) {
		early := completed.Add(-time.Second)
		changed := c
		changed.CompletedAt = &early
		if result := read(changed, row, false); result.Change != "unconfirmed" || result.Outcome != "unverified" {
			t.Fatal(result)
		}
	})
	t.Run("missing approval", func(t *testing.T) {
		changed := c
		changed.Approval = nil
		result := read(changed, row, false)
		if validRestartPermission(&changed, &r) || result.Outcome != "unverified" || result.ActionCardID != "" || result.NextStep != "check_approval" {
			t.Fatal(result)
		}
	})
	t.Run("owner access revoked", func(t *testing.T) {
		changed := c
		changed.OwnerSubjectID = "former-owner"
		if read(changed, row, false) != nil {
			t.Fatal("former owner receipt exposed")
		}
	})
	for _, test := range []struct {
		name   string
		change func(*controlplane.ServiceRuntime)
	}{
		{"ambiguous", func(s *controlplane.ServiceRuntime) { s.HealthState = "unknown" }},
		{"pre-completion", func(s *controlplane.ServiceRuntime) { s.ObservedAt = &completed }},
		{"missing probe", func(s *controlplane.ServiceRuntime) { s.ObservedAt = nil }},
		{"wrong inventory", func(s *controlplane.ServiceRuntime) { s.Metadata = nil }},
		{"future probe", func(s *controlplane.ServiceRuntime) { future := now.Add(time.Minute); s.ObservedAt = &future }},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := row
			test.change(&changed)
			result := read(c, changed, false)
			if result.Outcome != "unverified" || result.Probe != "unknown" || result.ObservedAt != nil || result.NextStep != "recheck_service" {
				t.Fatal(result)
			}
		})
	}
	t.Run("regression supersedes success even after spontaneous recovery", func(t *testing.T) {
		changed := row
		changed.HealthState = "unhealthy"
		if result := read(c, changed, true); result.Outcome != "unhealthy" || result.NextStep != "inspect_service" {
			t.Fatal(result)
		}
		if result := read(c, row, true); result.Outcome != "superseded" {
			t.Fatal(result)
		}
	})
}
