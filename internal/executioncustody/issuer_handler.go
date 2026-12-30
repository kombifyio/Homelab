package executioncustody

import (
	"encoding/base64"
	"errors"
	"net/http"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
)

// CallerGrant is deployment authority installed by the privileged Execution
// operator, never supplied by the user-facing process or request body. One
// dedicated key has one caller, tenant and host Owner, with explicit deployments.
type CallerGrant struct {
	Caller              string   `json:"caller"`
	OwnerID             string   `json:"owner_id"`
	DeploymentAdmission string   `json:"deployment_admission,omitempty"`
	PublicKey           string   `json:"public_key"`
	TenantID            string   `json:"tenant_id"`
	OwnerRef            string   `json:"owner_ref"`
	DeploymentIDs       []string `json:"deployment_ids"`
}

// NewRemoteHandler exposes the existing issuer, not a second signing or wallet
// authority. Authentication binds every request to its exact body and route.
func NewRemoteHandler(issuer *Issuer, grants map[string]CallerGrant, provider *Provider) (http.Handler, error) {
	if issuer == nil || len(grants) == 0 || !remoteProviderReady(provider) {
		return nil, errors.New("advanced issuer requires its retained key and explicit caller grants")
	}
	registry, err := admitCallerGrants(grants)
	if err != nil {
		return nil, err
	}
	core := &remoteIssuer{issuer: issuer, provider: provider, callers: registry}
	return servicecall.RequireBoundServiceAuth(servicecall.BoundRequestConfig{Config: servicecall.Config{ServiceName: RemoteAudience, CallerPublicKeys: registry.keys, RequireEd25519: true, AllowedCallers: registry.names, Enabled: true}, RequiredScope: remoteScope, MaxBodyBytes: remoteBodyLimit})(core), nil
}

// remoteProviderReady reports whether every authority the remote surface
// dispatches to is installed.
func remoteProviderReady(provider *Provider) bool {
	return provider != nil && provider.Database != nil && provider.AuditDatabase != nil && provider.Runtime != nil &&
		provider.Actions.LeaseManager != nil && provider.Actions.LeaseDecommissioner != nil && provider.Power != nil &&
		provider.Channel != nil && provider.Envelopes != nil && len(provider.BindingBase) != 0
}

// callerRegistry holds the admitted grants by the lookups a request needs.
type callerRegistry struct {
	keys        map[string]servicecall.CallerPublicKey
	byCaller    map[string]CallerGrant
	kidByCaller map[string]string
	names       []string
}

// admitCallerGrants requires every grant to be complete and each caller to
// have exactly one.
func admitCallerGrants(grants map[string]CallerGrant) (callerRegistry, error) {
	registry := callerRegistry{
		keys:        map[string]servicecall.CallerPublicKey{},
		byCaller:    map[string]CallerGrant{},
		kidByCaller: map[string]string{},
	}
	for kid, grant := range grants {
		key, err := decodePublicKey(grant.PublicKey)
		if err != nil || !callerGrantComplete(kid, grant) {
			return callerRegistry{}, errors.New("advanced issuer caller grant is incomplete")
		}
		if _, exists := registry.byCaller[grant.Caller]; exists {
			return callerRegistry{}, errors.New("advanced issuer caller has ambiguous grants")
		}
		for _, deployment := range grant.DeploymentIDs {
			if !deploymentIDPattern.MatchString(deployment) {
				return callerRegistry{}, errors.New("advanced issuer caller deployment is invalid")
			}
		}
		registry.keys[kid] = servicecall.CallerPublicKey{Service: grant.Caller, Key: key}
		registry.byCaller[grant.Caller] = grant
		registry.kidByCaller[grant.Caller] = kid
		registry.names = append(registry.names, grant.Caller)
	}
	return registry, nil
}

// callerGrantComplete accepts a grant that names its caller, tenant and Owner
// and is either fixed to listed deployments or admitted by owned records.
func callerGrantComplete(kid string, grant CallerGrant) bool {
	if !callerKeyIDPattern.MatchString(kid) || !stackIDPattern.MatchString(grant.Caller) || grant.TenantID == "" || grant.OwnerID == "" {
		return false
	}
	ownedRecords := grant.DeploymentAdmission == "owned-records" && grant.OwnerRef == "" && grant.DeploymentIDs != nil && len(grant.DeploymentIDs) == 0
	fixed := grant.DeploymentAdmission == "" && ownerRefPattern.MatchString(grant.OwnerRef) && len(grant.DeploymentIDs) > 0
	return ownedRecords || fixed
}

func decodePublicKey(value string) ([]byte, error) {
	key, err := base64.RawStdEncoding.Strict().DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, errors.New("advanced issuer caller public key is invalid")
	}
	return key, nil
}
