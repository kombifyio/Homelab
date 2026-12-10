package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"

	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

// Journey D's correlated server read (platform-7rni.6.17.1.3).
//
// The fresh paid person's own request declares the correlation once, as the
// Journey D headers Cloud's continuation sends with it. Homelab then keeps the
// product's own typed step receipt under that correlation, and this machine
// route returns it to the product's registered GitHub workflow, which signs it
// with its own service identity. No person credential, no Cloud-supplied
// receipt and no standing tenant takes part in either half.
const (
	// JourneyDReceiptPath is the reader route.
	JourneyDReceiptPath = "/api/v1/internal/ril/journey-d/step-receipts"
	// JourneyDReaderCaller is the only admitted caller identity.
	JourneyDReaderCaller = "homelab-operations"
	// JourneyDReaderScope is the only admitted scope.
	JourneyDReaderScope = "homelab:journey-d-read"
	// JourneyDReadProtocol is the registered reader protocol this route serves.
	JourneyDReadProtocol = "JOURNEY_D_CORRELATED_SERVER_READ_V1"

	journeyDCandidateHeader   = "X-Journey-D-Candidate"
	journeyDCorrelationHeader = "X-Journey-D-Correlation"
	journeyDCloudRunHeader    = "X-Journey-D-Cloud-Run"

	journeyDMaxBodyBytes = 2048
)

var journeyDOpaqueHeaderValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// JourneyDReceiptConfig carries the journal the route reads.
type JourneyDReceiptConfig struct {
	Journal *journal.Store
}

// RegisterJourneyDReceiptRoute exposes POST JourneyDReceiptPath as a
// request-bound machine route of the Journey D reader identity.
func RegisterJourneyDReceiptRoute(r *httpx.Router, cfg JourneyDReceiptConfig) {
	if r == nil {
		return
	}
	r.POST(JourneyDReceiptPath, func(e *httpx.Event) error {
		auth, err := serviceauth.Apply(servicecall.Config{ServiceName: "homelab", Enabled: true, RequireEd25519: true, AllowedCallers: []string{JourneyDReaderCaller}})
		if err != nil || cfg.Journal == nil {
			httpx.Error(e, http.StatusServiceUnavailable, "journey_d_reader_unavailable", "Journey D reader unavailable", nil)
			return nil
		}
		auth.Secret, auth.SecretNext = "", ""
		servicecall.RequireBoundServiceAuth(servicecall.BoundRequestConfig{Config: auth, RequiredScope: JourneyDReaderScope, MaxBodyBytes: journeyDMaxBodyBytes})(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			serveJourneyDReceipts(w, request, cfg.Journal)
		})).ServeHTTP(e.Response, e.Request)
		return nil
	})
}

// journeyDReceiptSelector is the reader's whole request: the selectors Cloud's
// continuation dispatches, and nothing that identifies a person.
type journeyDReceiptSelector struct {
	CandidateID      string `json:"candidate_id"`
	RunCorrelationID string `json:"run_correlation_id"`
	CloudRunID       string `json:"cloud_run_id"`
	PersonRef        string `json:"person_ref"`
	TenantRef        string `json:"tenant_ref"`
	ReaderDispatchID string `json:"reader_dispatch_id"`
}

func serveJourneyDReceipts(w http.ResponseWriter, request *http.Request, store *journal.Store) {
	caller := servicecall.FromContext(request.Context())
	if caller == nil || caller.Service != JourneyDReaderCaller {
		writeJourneyDError(w, http.StatusForbidden, "journey_d_reader_identity_denied")
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, journeyDMaxBodyBytes+1))
	if err != nil || len(body) > journeyDMaxBodyBytes {
		writeJourneyDError(w, http.StatusBadRequest, "journey_d_reader_request_invalid")
		return
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	var selector journeyDReceiptSelector
	if decoder.Decode(&selector) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeJourneyDError(w, http.StatusBadRequest, "journey_d_reader_request_invalid")
		return
	}
	binding := journal.Binding{
		CorrelationID: strings.TrimSpace(selector.RunCorrelationID),
		CandidateID:   strings.TrimSpace(selector.CandidateID),
		CloudRunID:    strings.TrimSpace(selector.CloudRunID),
		PersonRef:     strings.TrimSpace(selector.PersonRef),
		TenantRef:     strings.TrimSpace(selector.TenantRef),
	}
	if !binding.Valid() || !journeyDOpaqueHeaderValue.MatchString(strings.TrimSpace(selector.ReaderDispatchID)) {
		writeJourneyDError(w, http.StatusBadRequest, "journey_d_reader_selectors_malformed")
		return
	}
	observation, err := store.Read(request.Context(), binding)
	if errors.Is(err, journal.ErrBindingMismatch) {
		writeJourneyDError(w, http.StatusConflict, "journey_d_reader_binding_mismatch")
		return
	}
	if err != nil {
		writeJourneyDError(w, http.StatusServiceUnavailable, "journey_d_reader_unavailable")
		return
	}
	if observation == nil {
		writeJourneyDError(w, http.StatusNotFound, "journey_d_reader_correlation_unknown")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"protocol": JourneyDReadProtocol,
		"binding":  observation.Binding,
		"action":   observation.Action,
	})
}

func writeJourneyDError(w http.ResponseWriter, status int, reasonCode string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "reason_code": reasonCode})
}

// RecordJourneyDBinding stores the correlation the fresh person's own request
// declared. The person is already authenticated and tenant-scoped by the caller;
// this function stores only the opaque references and never reads tenant data.
// A request without all three Journey D headers declares no correlation and
// stores nothing, and a failed write never fails the caller's own read.
func RecordJourneyDBinding(ctx context.Context, store *journal.Store, header http.Header, tenantID, ownerID string) {
	if store == nil || header == nil {
		return
	}
	candidate := strings.TrimSpace(header.Get(journeyDCandidateHeader))
	correlation := strings.TrimSpace(header.Get(journeyDCorrelationHeader))
	// The Cloud run is declared where the caller has one to declare: Cloud's
	// continuation sets the candidate and correlation headers, and a reader
	// selector then compares the Cloud run only when the binding carries it.
	cloudRun := strings.TrimSpace(header.Get(journeyDCloudRunHeader))
	if candidate == "" || correlation == "" {
		return
	}
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerID) == "" {
		return
	}
	binding := journal.Binding{
		CorrelationID: correlation,
		CandidateID:   candidate,
		CloudRunID:    cloudRun,
		PersonRef:     journal.Opaque(strings.TrimSpace(ownerID)),
		TenantRef:     journal.Opaque(strings.TrimSpace(tenantID)),
	}
	_ = store.Bind(ctx, binding)
}
