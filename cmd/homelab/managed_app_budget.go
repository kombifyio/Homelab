package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

const managedAppBudgetPath = "/api/v1/internal/entitlements/budgets"

type managedAppBudgetReader struct {
	origin string
	client *http.Client
}

func newManagedAppBudgetReader() (*managedAppBudgetReader, error) {
	config, err := serviceauth.Apply(servicecall.Config{})
	if err != nil || config.SigningKey == nil {
		return nil, fmt.Errorf("managed App budgets require Homelab's Ed25519 service identity")
	}
	origin := strings.TrimRight(os.Getenv("HOMELAB_CLOUD_URL"), "/")
	if origin == "" {
		origin = "https://app.kombify.io"
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" {
		return nil, fmt.Errorf("managed App budgets require the Cloud HTTPS origin")
	}
	return &managedAppBudgetReader{origin: origin, client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (r *managedAppBudgetReader) Read(ctx context.Context, id providercontrol.ManagedAppIdentity) (providercontrol.ManagedAppBudget, error) {
	var budget providercontrol.ManagedAppBudget
	requestID, err := r.read(ctx, "entitlements.managed-app-slots:read", id.SubjectID, id.TenantID, &budget)
	if errors.Is(err, errCloudBudgetRefused) {
		return providercontrol.ManagedAppBudget{}, &providercontrol.ManagedAppRefusal{Code: "budget_refused", Repair: "Restore the account's authoritative Cloud Managed App allowance."}
	}
	if err != nil {
		return providercontrol.ManagedAppBudget{}, err
	}
	if budget.AccountID == "" || budget.Subject != id.SubjectID || budget.RequestedTenantID != id.TenantID || budget.RequestID != requestID || budget.Limit < 0 || budget.Limit > 100000 || !budget.ValidUntil.After(time.Now()) || budget.ValidUntil.After(time.Now().Add(30*time.Second)) {
		return providercontrol.ManagedAppBudget{}, fmt.Errorf("cloud Managed App budget binding or freshness invalid")
	}
	return budget, nil
}

// errCloudBudgetRefused is an answer of Cloud that is not a budget.
var errCloudBudgetRefused = errors.New("cloud refused the budget")

// cloudRefusal is an answer of Cloud other than 200 with its closed reason code.
type cloudRefusal struct {
	status int
	reason string
}

func (e *cloudRefusal) Error() string {
	return fmt.Sprintf("%v: status %d", errCloudBudgetRefused, e.status)
}
func (e *cloudRefusal) Unwrap() error { return errCloudBudgetRefused }

// read asks Cloud what one person's plan includes, under one closed scope, and
// decodes the answer strictly. The request names the person and the
// organization it is for; the caller compares both with the answer.
func (r *managedAppBudgetReader) read(ctx context.Context, scope, subject, tenantID string, into any) (requestID string, err error) {
	return r.call(ctx, http.MethodGet, managedAppBudgetPath, scope, subject, tenantID, nil, into)
}

// call sends one request to Cloud's internal API for one person. The token is
// bound to method, path and body and lives a minute.
func (r *managedAppBudgetReader) call(ctx context.Context, method, path, scope, subject, tenantID string, body []byte, into any) (requestID string, err error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	requestID = hex.EncodeToString(nonce)
	binding, err := servicecall.NewRequestBinding(method, path, body)
	if err != nil {
		return "", err
	}
	now := time.Now()
	// The common machine-only IssueBoundToken deliberately omits OBO. These
	// contracts require both; sign the canonical typed service claims.
	payload, err := json.Marshal(servicecall.Claims{Iss: "kombify-homelab", Aud: "kombify-cloud", Svc: "homelab", Scope: scope, Iat: now.Unix(), Exp: now.Add(60 * time.Second).Unix(), RequestID: requestID, RequestBinding: &binding, OnBehalfOf: &servicecall.OnBehalfOf{Sub: subject, OrgID: tenantID}})
	if err != nil {
		return "", err
	}
	token, ok, err := serviceauth.SignEdDSA(payload)
	if err != nil || !ok {
		return "", fmt.Errorf("cloud budget signing unavailable")
	}
	request, err := http.NewRequestWithContext(ctx, method, r.origin+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set(servicecall.HeaderServiceAuth, token)
	request.Header.Set("X-Request-ID", requestID)
	if len(body) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := r.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("cloud budget unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var refusal struct {
			ReasonCode string `json:"reason_code"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&refusal)
		return "", &cloudRefusal{status: response.StatusCode, reason: refusal.ReasonCode}
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(into) != nil || decoder.Decode(new(any)) != io.EOF {
		return "", fmt.Errorf("cloud budget answer is invalid")
	}
	return requestID, nil
}
