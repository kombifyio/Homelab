package controlplane

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/core"
)

// OperatorSelfDisclosure is one principal's persisted voluntary
// self-disclosure (KOMBIFY-DESIGN-SYSTEM-STANDARD.md §9.4). Disclosure holds the raw,
// already normalized answers; the capability profile is derived from them by
// the Unifier and is never stored.
type OperatorSelfDisclosure struct {
	ID             string
	TenantID       string
	OwnerSubjectID string
	Source         string
	Disclosure     core.OperatorSelfDisclosure
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// OperatorSelfDisclosureValue is the writable value used by an optional atomic
// comparison. A conditional replacement never creates a missing record.
type OperatorSelfDisclosureValue struct {
	Source     string                      `json:"source"`
	Disclosure core.OperatorSelfDisclosure `json:"disclosure"`
}

// OperatorSelfDisclosureStore persists self-disclosures per tenant and
// principal. Upsert replaces the whole disclosure: the operator's latest
// answers are the truth, and an unanswered question means "not told".
type OperatorSelfDisclosureStore interface {
	GetOperatorSelfDisclosure(ctx context.Context, tenantID, ownerSubjectID string) (*OperatorSelfDisclosure, error)
	UpsertOperatorSelfDisclosure(ctx context.Context, disclosure OperatorSelfDisclosure, ifUnchanged *OperatorSelfDisclosureValue) (*OperatorSelfDisclosure, error)
}

// Self-disclosure sources record how the answers reached the store, so
// answers an operator typed stay distinguishable from answers a link carried.
const (
	// OperatorSelfDisclosureSourceLink marks answers that arrived as URL state
	// (the Cloud Finder hand-off or any other link) and that the operator
	// confirmed in Homelab before they were stored.
	OperatorSelfDisclosureSourceLink = "link"
	// OperatorSelfDisclosureSourceHomelab marks answers the operator typed
	// in a Homelab surface.
	OperatorSelfDisclosureSourceHomelab = "homelab"
	// OperatorSelfDisclosureSourceLegacyCloud marks rows the wizard stored
	// straight from a link, before a confirmation was required. Such rows stay
	// readable; nothing writes this source any more.
	OperatorSelfDisclosureSourceLegacyCloud = "cloud"
)

// normalizeOperatorSelfDisclosure validates the record and returns a trimmed
// copy whose answers are in closed-vocabulary form. The input is not modified.
func normalizeOperatorSelfDisclosure(disclosure OperatorSelfDisclosure) (OperatorSelfDisclosure, error) {
	out := *cloneOperatorSelfDisclosure(disclosure)
	out.ID = strings.TrimSpace(out.ID)
	out.TenantID = strings.TrimSpace(out.TenantID)
	out.OwnerSubjectID = strings.TrimSpace(out.OwnerSubjectID)
	if out.ID == "" {
		return out, fmt.Errorf("controlplane: self-disclosure id required")
	}
	if out.TenantID == "" {
		return out, fmt.Errorf("controlplane: tenant id required")
	}
	if out.OwnerSubjectID == "" {
		return out, fmt.Errorf("controlplane: owner subject id required")
	}
	switch out.Source {
	case OperatorSelfDisclosureSourceLink, OperatorSelfDisclosureSourceHomelab:
	default:
		return out, fmt.Errorf("controlplane: self-disclosure source %q is not valid", out.Source)
	}
	if err := out.Disclosure.Normalize(); err != nil {
		return out, fmt.Errorf("controlplane: self-disclosure: %w", err)
	}
	return out, nil
}

func cloneOperatorSelfDisclosure(disclosure OperatorSelfDisclosure) *OperatorSelfDisclosure {
	out := disclosure
	out.Disclosure.Goals = append([]string(nil), disclosure.Disclosure.Goals...)
	out.Disclosure.Hardware = append([]string(nil), disclosure.Disclosure.Hardware...)
	out.Disclosure.Motivations = append([]string(nil), disclosure.Disclosure.Motivations...)
	return &out
}

// OperatorSelfDisclosureSchemaLock is shared by Release 1a writers and the
// Release 1b exclusive cutover migration. It must remain stable across releases.
const OperatorSelfDisclosureSchemaLock int64 = 684022179318218

var ErrSelfDisclosureV2Disabled = errors.New("setup_autonomy is unavailable until the self-disclosure schema cutover")

func sameOperatorSelfDisclosure(stored *OperatorSelfDisclosure, expected *OperatorSelfDisclosureValue) bool {
	return stored != nil && stored.Source == expected.Source &&
		reflect.DeepEqual(stored.Disclosure.Canonical(), expected.Disclosure.Canonical())
}

func selfDisclosureForWrite(incoming core.OperatorSelfDisclosure, stored *OperatorSelfDisclosure, writeV2 bool) (core.OperatorSelfDisclosure, error) {
	if !writeV2 {
		if incoming.SetupAutonomy != "" {
			return incoming, ErrSelfDisclosureV2Disabled
		}
		if incoming.Experience == "" {
			incoming.Experience = core.SelfDisclosureLegacyExperience(incoming.TechAffinity)
		}
		incoming.TechAffinity, incoming.SchemaMode = "", ""
		return incoming, nil
	}
	// Old UI tabs echo the GET projection before replacing experience. The
	// explicitly supplied experience wins over that stale tech_affinity.
	if incoming.Experience != "" {
		incoming.TechAffinity = core.SelfDisclosureTechAffinity(incoming.Experience)
	}
	if incoming.SetupAutonomy == "" && stored != nil {
		incoming.SetupAutonomy = stored.Disclosure.SetupAutonomy
	}
	return incoming.Canonical(), nil
}

func projectOperatorSelfDisclosure(row *OperatorSelfDisclosure, writeV2 bool) {
	if !writeV2 {
		if row.Disclosure.Experience == "" && row.Disclosure.TechAffinity != "" {
			row.Disclosure.Experience = core.SelfDisclosureLegacyExperience(row.Disclosure.TechAffinity)
		}
		row.Disclosure.TechAffinity = ""
		row.Disclosure.SchemaMode = ""
		return
	}
	affinity := row.Disclosure.Canonical().TechAffinity
	row.Disclosure.Experience = core.SelfDisclosureLegacyExperience(affinity)
	row.Disclosure.TechAffinity = affinity
	row.Disclosure.SchemaMode = "v2"
}
