package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// adoptionDraftStore reports one server's observed Home Assistant installations.
type adoptionDraftStore struct {
	*connectorAuthorityStore
	others  []controlplane.ServiceRuntime
	plan    controlplane.Job
	jobsErr error
	// adoption is the durable job of the plan's one execution.
	adoption *controlplane.Job
}

func (s *adoptionDraftStore) ListServiceRuntimes(context.Context, string, string, string) ([]controlplane.ServiceRuntime, error) {
	return append([]controlplane.ServiceRuntime{s.row}, s.others...), nil
}

// GetJob leaves the payload out, as PostgreSQL does.
func (s *adoptionDraftStore) GetJob(ctx context.Context, tenant, id string) (*controlplane.Job, error) {
	job, err := s.GetJobForRecovery(ctx, tenant, id)
	if err != nil {
		return nil, err
	}
	public := *job
	public.Payload = nil
	return &public, nil
}

func (s *adoptionDraftStore) GetJobForRecovery(_ context.Context, _, id string) (*controlplane.Job, error) {
	if s.jobsErr != nil {
		return nil, s.jobsErr
	}
	if s.adoption != nil && id == s.adoption.ID {
		return s.adoption, nil
	}
	if id != s.plan.ID {
		return nil, controlplane.ErrNotFound
	}
	return &s.plan, nil
}

func (s *adoptionDraftStore) CreateJob(_ context.Context, r controlplane.UpsertJobRequest) (*controlplane.Job, error) {
	if s.adoption != nil {
		return nil, controlplane.ErrConflict
	}
	s.adoption = &controlplane.Job{ID: r.ID, TenantID: r.TenantID, StackID: r.StackID, State: r.State, Result: r.Result}
	return s.adoption, nil
}

func (s *adoptionDraftStore) ApplyServiceEvent(_ context.Context, event controlplane.ServiceEvent) (*controlplane.ServiceEventResult, error) {
	if event.ExpectedRevision == nil || *event.ExpectedRevision != s.row.Revision {
		return nil, controlplane.ErrConflict
	}
	s.row.Metadata = event.Runtime.Metadata
	s.row.Revision++
	return &controlplane.ServiceEventResult{Service: &s.row, Revision: s.row.Revision, Applied: true}, nil
}

func adoptionDraftFixture(t *testing.T) (*adoptionDraftStore, *serviceRuntimeHandlers) {
	t.Helper()
	now := time.Now().UTC()
	base, h := connectorOwnerFixture(now)
	base.server.LastHeartbeatAt, base.server.SourceObservedAt = &now, &now
	base.row.ManagementState, base.row.Name = "observed", "home-assistant"
	base.row.Metadata["image"] = "ghcr.io/home-assistant/home-assistant:2026.12.1"
	base.row.Metadata["platform_type"] = "docker"
	s := &adoptionDraftStore{connectorAuthorityStore: base}
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	evidence := stackkitcommand.ApplicationEvidence{
		ProfileRef: stackkitcommand.HomeAssistantAdoptionProfile, Mode: adoptionModeInPlace, PlanDigest: digest("1"),
		Source: stackkitcommand.ApplicationSource{
			ContainerID: strings.Repeat("a", 64), Revision: digest("2"), ConfigMount: "bind:/srv/ha", NetworkMode: "host",
			PreservedDevices: []string{"/dev/ttyUSB0"}, HasExternalRecorder: true,
			Instance:      &stackkitcommand.ApplicationInstance{Identity: "home-assistant-" + strings.Repeat("e", 32), InstallationType: "container", Version: "2026.12.1"},
			Configuration: &stackkitcommand.ApplicationConfiguration{Integrations: []string{"hue", "mqtt"}, MQTTBroker: "other_host", Unreadable: []string{"automations.yaml"}},
		},
		PreservedFields: []string{"accounts", "configuration", "persistentData"}, AdmittedOperations: []string{"verify", "start", "stop", "restart", "release"},
	}
	s.plan = controlplane.Job{ID: "plan", TenantID: "org", StackID: "stack", State: "completed", CompletedAt: &now,
		Payload: map[string]any{"owner_id": "owner"},
		Result: map[string]any{
			"service_action_receipt": map[string]any{"service_id": "measured", "action": jobs.StackKitLifecycleApplicationInspect},
			"application_evidence":   stackkitcommand.ApplicationEvidenceMap(evidence),
			"application_binding":    jobs.ApplicationLifecycleBinding{ContainerID: strings.Repeat("a", 64), ServerID: "server", ExpectedServiceRevision: 7},
		}}
	h.store, h.stacks, h.servers, h.jobs, h.orch = s, s, s, s, s
	return s, h
}

// ownerSession is the browser session the household owner gets at sign-in.
func ownerSession(t *testing.T, r *http.Request) *http.Request {
	t.Helper()
	cfg := sessionpolicy.BrowserSessionConfig("adoption-consent", bytes.Repeat([]byte{7}, 32))
	mgr, err := authsession.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := sessionpolicy.NewBrowser(cfg, mgr, "homelab_session", true)
	if err != nil {
		t.Fatal(err)
	}
	claims := authsession.Claims{Subject: "owner", TenantID: "org"}
	raw, err := mgr.Issue(claims)
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	authsession.SetSessionCookie(login, "homelab_session", raw, true)
	browser.StampLogin(login.Header())
	r = r.Clone(authsession.WithClaims(r.Context(), &claims))
	for _, c := range login.Result().Cookies() {
		r.AddCookie(c)
	}
	return r.WithContext(browser.WithSignIn(r.Context(), r))
}

func callAdoption(t *testing.T, handler func(*httpx.Event) error, body any, want int) map[string]any {
	t.Helper()
	return callAdoptionAs(t, handler, ownerSession, body, want)
}

// asAgent carries the owner's subject without their own sign-in.
func asAgent(_ *testing.T, r *http.Request) *http.Request { return r }

func callAdoptionAs(t *testing.T, handler func(*httpx.Event) error, signIn func(*testing.T, *http.Request) *http.Request, body any, want int) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/services/measured/adoption-plans/plan", bytes.NewReader(raw))
	req.SetPathValue("serviceId", "measured")
	req.SetPathValue("planId", "plan")
	req.Header.Set("Idempotency-Key", "adopt-once")
	req = signIn(t, req)
	rec := httptest.NewRecorder()
	err := handler(&httpx.Event{Request: req, Response: rec, Auth: &httpx.Principal{Id: "owner", Identity: &identity.Identity{UserID: "owner", OrgID: "org"}}})
	if (err != nil && err != httpx.ErrResponseWritten) || rec.Code != want {
		t.Fatalf("status %d, want %d (%v): %s", rec.Code, want, err, rec.Body.String())
	}
	var out struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Data
}

// An application adopted before consents were kept is operated again only after
// the owner approved it; the approval itself sends nothing to the server.
func TestAdoptedApplicationNeedsItsOwnersConsent(t *testing.T) {
	s, h := adoptionDraftFixture(t)
	var evidence stackkitcommand.ApplicationEvidence
	if err := decodeRetained(s.plan.Result["application_evidence"], &evidence); err != nil {
		t.Fatal(err)
	}
	evidence.Status = "verified"
	s.row.ManagementState = "managed"
	s.row.Metadata["application_adoption"] = stackkitcommand.ApplicationEvidenceMap(evidence)
	if !h.adoptionAvailability(t.Context(), s.row, nil, nil).ConsentRequired {
		t.Fatal("a missing consent is not shown")
	}
	read := func(want string) jobs.ApplicationConsent {
		t.Helper()
		answer := callAdoption(t, h.readAdoptedConsent, nil, http.StatusOK)
		var consent jobs.ApplicationConsent
		if err := decodeRetained(answer["consent"], &consent); err != nil || answer["status"] != want {
			t.Fatalf("consent = %+v, %v", answer, err)
		}
		return consent
	}
	offer := read("required")
	body := map[string]any{"consent_digest": offer.Digest, "approve_by": offer.ApproveBy}
	callAdoptionAs(t, h.approveAdoptedConsent, asAgent, body, http.StatusForbidden)
	callAdoption(t, h.approveAdoptedConsent, map[string]any{"consent_digest": offer.Digest, "approve_by": offer.ApproveBy.Add(-time.Minute)}, http.StatusConflict)
	callAdoption(t, h.approveAdoptedConsent, map[string]any{"consent_digest": offer.Digest, "approve_by": offer.ApproveBy.Add(time.Hour)}, http.StatusBadRequest)
	if jobs.ApplicationConsentAllows(&s.row, "org", "owner", "restart") {
		t.Fatal("a refused approval gave a right")
	}
	callAdoption(t, h.approveAdoptedConsent, body, http.StatusOK)
	read("given")
	if len(s.changes) != 0 {
		t.Fatal("the approval sent something to the server")
	}
	for _, tc := range []struct {
		tenant, owner, right string
		want                 bool
	}{{"org", "owner", "restart", true}, {"org", "owner", "update", false}, {"org-2", "owner", "restart", false}, {"org", "member", "restart", false}} {
		if jobs.ApplicationConsentAllows(&s.row, tc.tenant, tc.owner, tc.right) != tc.want {
			t.Fatalf("%+v", tc)
		}
	}
	s.stack.OwnerSubjectID = "new-owner"
	if !h.adoptionAvailability(t.Context(), s.row, nil, nil).ConsentRequired {
		t.Fatal("the former owner's consent is shown as the new owner's")
	}
	s.row.Metadata["container_id"] = strings.Repeat("c", 64)
	if jobs.ApplicationConsentAllows(&s.row, "org", "owner", "restart") {
		t.Fatal("the consent moved to another container")
	}
}
