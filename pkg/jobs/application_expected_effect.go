package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

const applicationExpectedEffectSchema = "homelab.expected-effect/v1"

// NamedEntity is one thing of an adopted Home Assistant and the name its
// household gave it there.
type NamedEntity struct {
	EntityID string `json:"entity_id"`
	Name     string `json:"name"`
}

// EffectValue is the one number a target may carry besides the state.
type EffectValue struct {
	Kind   string  `json:"kind"`
	Amount float64 `json:"amount"`
}

// EffectTarget says in plain terms what proves that an installation works: when
// the trigger changes, this automation brings the device to this state.
type EffectTarget struct {
	Trigger    NamedEntity  `json:"trigger"`
	Automation NamedEntity  `json:"automation"`
	Device     NamedEntity  `json:"device"`
	State      string       `json:"state"`
	Value      *EffectValue `json:"value,omitempty"`
}

// ApplicationExpectedEffect is the target one household owner confirmed for one
// adopted installation. It grants nothing and is only ever compared.
type ApplicationExpectedEffect struct {
	Schema         string       `json:"schema"`
	HouseholdID    string       `json:"household_id"`
	DecidedBy      string       `json:"decided_by"`
	ServiceID      string       `json:"service_id"`
	ServerID       string       `json:"server_id"`
	ContainerID    string       `json:"container_id"`
	PlanDigest     string       `json:"plan_digest"`
	SourceRevision string       `json:"source_revision"`
	Target         EffectTarget `json:"target"`
	ConfirmedAt    time.Time    `json:"confirmed_at"`
	Digest         string       `json:"digest"`
}

func (e ApplicationExpectedEffect) digest() string {
	e.Digest = ""
	raw, _ := json.Marshal(e)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ConfirmExpectedEffect binds a target to the household, the installation, the
// adoption and the consent in force. Without that consent there is none.
func ConfirmExpectedEffect(service *controlplane.ServiceRuntime, tenantID, ownerID string, target EffectTarget, now time.Time) *ApplicationExpectedEffect {
	if !ApplicationConsentAllows(service, tenantID, ownerID, "verify") {
		return nil
	}
	consent := ServiceApplicationConsent(service)
	effect := ApplicationExpectedEffect{
		Schema: applicationExpectedEffectSchema, HouseholdID: tenantID, DecidedBy: ownerID,
		ServiceID: service.ID, ServerID: service.ServerID, ContainerID: consent.ContainerID,
		PlanDigest: consent.PlanDigest, SourceRevision: consent.SourceRevision,
		Target: target, ConfirmedAt: now.UTC(),
	}
	effect.Digest = effect.digest()
	return &effect
}

// ServiceExpectedEffect returns the target in force. One that was confirmed by
// another owner, for another installation or adoption, or whose consent ended,
// counts as missing.
func ServiceExpectedEffect(service *controlplane.ServiceRuntime, tenantID, ownerID string) *ApplicationExpectedEffect {
	if service == nil || service.Metadata[controlplane.ServiceExpectedEffectKey] == nil {
		return nil
	}
	raw, err := json.Marshal(service.Metadata[controlplane.ServiceExpectedEffectKey])
	if err != nil {
		return nil
	}
	var effect ApplicationExpectedEffect
	if json.Unmarshal(raw, &effect) != nil || effect.Digest != effect.digest() {
		return nil
	}
	current := ConfirmExpectedEffect(service, tenantID, ownerID, effect.Target, effect.ConfirmedAt)
	if current == nil || current.Digest != effect.Digest {
		return nil
	}
	return &effect
}

// ExpectedEffectMap is the retained form of a confirmed target.
func ExpectedEffectMap(effect *ApplicationExpectedEffect) map[string]any {
	raw, _ := json.Marshal(effect)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}
