package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"

	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

// Journey D's fresh-tenant Guard admission read (platform-7rni.6.17.1.4).
//
// The paid journey registers a new person and organization each run, so no
// standing shared Guard can execute it: the product keeps its own record of the
// managed runtime admission behind the server that tenant's run used, and of the
// Guard serving it. This machine route returns that record to the product's
// registered GitHub workflow after Cloud cancelled and deleted the customer, in
// the same service identity, request binding and scope as the correlated step
// read. No person credential, no Cloud-supplied receipt and no standing tenant
// takes part.
const (
	// JourneyDGuardPath is the Guard admission reader route.
	JourneyDGuardPath = "/api/v1/internal/ril/journey-d/guard-admission"
)

// JourneyDGuardConfig carries the journal the route reads.
type JourneyDGuardConfig struct {
	Journal *journal.Store
}

// RegisterJourneyDGuardRoute exposes POST JourneyDGuardPath as a request-bound
// machine route of the Journey D reader identity.
func RegisterJourneyDGuardRoute(r *httpx.Router, cfg JourneyDGuardConfig) {
	if r == nil {
		return
	}
	r.POST(JourneyDGuardPath, func(e *httpx.Event) error {
		auth, err := serviceauth.Apply(servicecall.Config{ServiceName: "homelab", Enabled: true, RequireEd25519: true, AllowedCallers: []string{JourneyDReaderCaller}})
		if err != nil || cfg.Journal == nil {
			httpx.Error(e, http.StatusServiceUnavailable, "journey_d_reader_unavailable", "Journey D reader unavailable", nil)
			return nil
		}
		auth.Secret, auth.SecretNext = "", ""
		servicecall.RequireBoundServiceAuth(servicecall.BoundRequestConfig{Config: auth, RequiredScope: JourneyDReaderScope, MaxBodyBytes: journeyDMaxBodyBytes})(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			serveJourneyDGuard(w, request, cfg.Journal)
		})).ServeHTTP(e.Response, e.Request)
		return nil
	})
}

func serveJourneyDGuard(w http.ResponseWriter, request *http.Request, store *journal.Store) {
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
	record, err := store.ReadGuard(request.Context(), binding)
	if errors.Is(err, journal.ErrBindingMismatch) {
		writeJourneyDError(w, http.StatusConflict, "journey_d_reader_binding_mismatch")
		return
	}
	if err != nil {
		writeJourneyDError(w, http.StatusServiceUnavailable, "journey_d_reader_unavailable")
		return
	}
	if record == nil {
		writeJourneyDError(w, http.StatusNotFound, "journey_d_reader_correlation_unknown")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"protocol": JourneyDReadProtocol,
		"binding":  record.Binding,
		"guard":    record.Guard,
	})
}
