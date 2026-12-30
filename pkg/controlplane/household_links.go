package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Household identity references implement the link authority of Kombify
// Connect decision D10: Homelab alone ties a Cloud (Auth0) subject to a
// homelab identity, because only Homelab reaches the node through its Guard.
// The homelab identity provider stays the authority for the person; a reference
// holds no credential, passkey, session or activation link.
const (
	HouseholdIdPPocketID = "pocket-id"
	HouseholdIdPTinyAuth = "tinyauth"

	HouseholdRoleOwner  = "owner"
	HouseholdRoleMember = "member"

	// An invitation alone never links. Only a verified Pocket ID OIDC login of
	// the invited person moves a reference to linked.
	HouseholdLinkInvited = "invited"
	HouseholdLinkLinked  = "linked"
)

// HomelabIdentityRef is the HomelabIdentityRefV1 record with its cloud subject
// and link state.
type HomelabIdentityRef struct {
	ReferenceID    string
	TenantID       string
	StackID        string
	IdP            string
	Username       string
	Role           string
	OwnerSubjectID string
	CloudSubject   string
	Email          string
	DisplayName    string
	Status         string
	InvitedAt      time.Time
	LinkedAt       *time.Time
	UpdatedAt      time.Time
}

// HouseholdLinkStore persists household identity references per tenant.
type HouseholdLinkStore interface {
	// UpsertHouseholdInvite records one invited member. A repeated invite for
	// the same cloud subject refreshes the mutable fields and never downgrades a
	// linked reference. A different cloud subject on the same username is a
	// conflict: a Pocket ID username belongs to exactly one person.
	UpsertHouseholdInvite(ctx context.Context, ref HomelabIdentityRef) (*HomelabIdentityRef, error)
	// MarkHouseholdLinked compares the immutable incarnation and proof-bound
	// identity atomically. A removed/recreated reference is never linked by
	// an old callback; missing or changed expectations return ErrNotFound.
	MarkHouseholdLinked(ctx context.Context, expected HomelabIdentityRef, at time.Time) (*HomelabIdentityRef, error)
	// DeleteHouseholdRef removes the reference of one cloud subject and returns
	// it, or ErrNotFound.
	DeleteHouseholdRef(ctx context.Context, tenantID, stackID, cloudSubject string) (*HomelabIdentityRef, error)
	// ListHouseholdRefsByOwner returns every reference of the owner's stacks,
	// ordered by stack and username.
	ListHouseholdRefsByOwner(ctx context.Context, tenantID, ownerSubjectID string) ([]HomelabIdentityRef, error)
}

// ErrHouseholdUsernameTaken means the Pocket ID username already belongs to a
// different cloud subject on this stack.
var ErrHouseholdUsernameTaken = errors.New("controlplane: household username belongs to another person")

func normalizeHouseholdRef(ref HomelabIdentityRef) (HomelabIdentityRef, error) {
	ref.TenantID = strings.TrimSpace(ref.TenantID)
	ref.StackID = strings.TrimSpace(ref.StackID)
	ref.Username = strings.TrimSpace(ref.Username)
	ref.OwnerSubjectID = strings.TrimSpace(ref.OwnerSubjectID)
	ref.CloudSubject = strings.TrimSpace(ref.CloudSubject)
	ref.Email = strings.TrimSpace(ref.Email)
	ref.DisplayName = strings.TrimSpace(ref.DisplayName)
	if ref.IdP == "" {
		ref.IdP = HouseholdIdPPocketID
	}
	if ref.Role == "" {
		ref.Role = HouseholdRoleMember
	}
	if ref.TenantID == "" || ref.StackID == "" || ref.Username == "" || ref.OwnerSubjectID == "" ||
		ref.CloudSubject == "" || ref.Email == "" {
		return HomelabIdentityRef{}, fmt.Errorf("controlplane: household reference requires tenant, stack, username, owner, cloud subject and email")
	}
	if ref.IdP != HouseholdIdPPocketID && ref.IdP != HouseholdIdPTinyAuth {
		return HomelabIdentityRef{}, fmt.Errorf("controlplane: unsupported household identity provider %q", ref.IdP)
	}
	if ref.Role != HouseholdRoleMember {
		return HomelabIdentityRef{}, fmt.Errorf("controlplane: only member references are projected")
	}
	ref.Status = HouseholdLinkInvited
	ref.LinkedAt = nil
	return ref, nil
}
