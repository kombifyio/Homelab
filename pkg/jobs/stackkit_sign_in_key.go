package jobs

import (
	"context"
	"encoding/json"
	"fmt"
)

// withHomeSignInKey returns the candidate a home's server gets. The passkeys of
// a home are bound to the address its sign-in key names. StackKits pins that
// key on the server when the home is founded, and the setup the owner changes
// here does not contain it, so a change handed over without it would take the
// sign-in address away from the home and lock its owner out (platform-9mw1xx).
// specHash names the document the server holds; "" and a hash this homelab did
// not save take the newest document that names a key.
func withHomeSignInKey(ctx context.Context, lifecycle StackKitLifecycleConfig, request StackKitLifecycleRequest, specHash string) ([]byte, error) {
	if lifecycle.SavedSpec == nil || len(request.CandidateSpecJSON) == 0 {
		return request.CandidateSpecJSON, nil
	}
	held, err := lifecycle.SavedSpec(ctx, request, specHash)
	if err == nil && held == nil && specHash != "" {
		held, err = lifecycle.SavedSpec(ctx, request, "")
	}
	if err != nil {
		return nil, fmt.Errorf("read the home's sign-in key: %w", err)
	}
	return withSignInKeyOf(held, request.CandidateSpecJSON)
}

// withSignInKeyOf copies identity.signInOwnerKey of the held setup into a
// candidate, also over another home's key. An own sign-in domain the owner named
// stays.
func withSignInKeyOf(held, candidate []byte) ([]byte, error) {
	if len(held) == 0 || len(candidate) == 0 {
		return candidate, nil
	}
	var home struct {
		Identity struct {
			SignInOwnerKey string `json:"signInOwnerKey"`
		} `json:"identity"`
	}
	if err := json.Unmarshal(held, &home); err != nil {
		return nil, fmt.Errorf("read the setup the home holds: %w", err)
	}
	if home.Identity.SignInOwnerKey == "" {
		return candidate, nil
	}
	var document map[string]any
	if err := json.Unmarshal(candidate, &document); err != nil {
		return nil, fmt.Errorf("read the candidate setup: %w", err)
	}
	identity := mapFromInterface(document["identity"])
	if identity["signInOwnerKey"] == home.Identity.SignInOwnerKey || stringFromInterface(identity["signInDomainOverride"]) != "" {
		return candidate, nil
	}
	if identity == nil {
		identity = map[string]any{}
	}
	identity["signInOwnerKey"] = home.Identity.SignInOwnerKey
	document["identity"] = identity
	return json.Marshal(document)
}
