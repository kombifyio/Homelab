package specv2

import (
	"context"
	"errors"
	"testing"
)

func modernPublicationSpec(methods ...any) map[string]any {
	return map[string]any{
		"kit":       map[string]any{"slug": KitSlugModern},
		"workloads": map[string]any{"photos": map[string]any{}, "vault": map[string]any{}},
		"bridge": map[string]any{
			"publications": []any{map[string]any{"serviceRef": "photos", "host": "photos.example.net"}},
			"policy": map[string]any{"allowedFlows": []any{map[string]any{
				"serviceRef": "photos", "ports": []any{2283}, "methods": methods,
			}}},
		},
	}
}

// modernSeedWithoutPublications is the Modern seed that publishes no Home
// application through the Cloud edge.
func modernSeedWithoutPublications() map[string]any {
	spec := modernPublicationSpec()
	bridge := spec["bridge"].(map[string]any)
	bridge["publications"] = []any{}
	bridge["policy"] = map[string]any{"allowedFlows": []any{}}
	return spec
}

func publicationIntent(serviceID string) WizardIntent {
	return WizardIntent{Access: AccessIntent{Publications: []ServicePublicationIntent{{ServiceID: serviceID, Exposure: AccessExposurePublic}}}}
}

// Only Modern Homelab publishes, and only what its pinned contract defines:
// a DNS-label service the stack selected, with an edge publication and a
// flow that can carry a sign-in or upload. Everything else is refused with
// its reason code; Homelab never authors a publication, port or flow.
func TestModernPublicationAdmitsOnlyContractDefinedServices(t *testing.T) {
	cases := []struct {
		name    string
		spec    map[string]any
		service string
		code    string
	}{
		{name: "wildcard id", spec: modernPublicationSpec("GET", "POST"), service: "*", code: PublicationRefusedServiceID},
		{name: "dotted id", spec: modernPublicationSpec("GET", "POST"), service: "photos.evil", code: PublicationRefusedServiceID},
		{name: "not selected", spec: modernPublicationSpec("GET", "POST"), service: "media", code: PublicationRefusedNotSelected},
		{name: "selected without contract publication", spec: modernPublicationSpec("GET", "POST"), service: "vault", code: PublicationRefusedContractMissing},
		{name: "read-only flow", spec: modernPublicationSpec("GET", "HEAD"), service: "photos", code: PublicationRefusedReadOnlyFlow},
		{name: "seed without publications", spec: modernSeedWithoutPublications(), service: "photos", code: PublicationRefusedContractMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var refused *PublicationProjectionError
			if err := admitModernPublications(tc.spec, publicationIntent(tc.service)); !errors.As(err, &refused) || refused.Code != tc.code {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}
	spec := modernPublicationSpec("GET", "HEAD", "POST")
	if err := admitModernPublications(spec, publicationIntent("photos")); err != nil {
		t.Fatalf("a contract-defined publication was refused: %v", err)
	}
	if len(spec["bridge"].(map[string]any)["publications"].([]any)) != 1 {
		t.Fatal("admitting a publication changed the contract's publications")
	}
}

func TestPublicationRefusedForEveryOtherKit(t *testing.T) {
	for _, kit := range []string{KitSlugBasement, KitSlugCloud} {
		spec := modernPublicationSpec("GET", "POST")
		spec["kit"] = map[string]any{"slug": kit}
		if err := admitModernPublications(spec, publicationIntent("photos")); err == nil {
			t.Fatalf("%s: a public publication was admitted", kit)
		}
	}
	seed := basementSeed()
	intent := foundIntent("my-homelab", "photos")
	intent.Access.Publications = []ServicePublicationIntent{{ServiceID: "photos", Exposure: AccessExposurePublic}}
	if _, err := project(seed, intent, "hl-1"); err == nil {
		t.Fatal("the Basement projection accepted a public publication")
	}
}

// While the owner's modern_homelab_founding flag is off a Modern projection
// with publications answers exactly as before the flag existed.
func TestModernPublicationRefusedWithoutTheFlag(t *testing.T) {
	intent := foundIntent("my-homelab", "photos")
	intent.KitAssignment.KitSlug = KitSlugModern
	intent.InstallZone, intent.DomainBase = "", "family.example.net"
	intent.Access.Publications = []ServicePublicationIntent{{ServiceID: "photos", Exposure: AccessExposurePublic}}
	_, err := project(modernSeed(), intent, "hl-1")
	if err == nil || err.Error() != "specv2: explicit public service publication is unavailable in the pinned StackKits release" {
		t.Fatalf("flag off: expected the unchanged refusal, got %v", err)
	}
	_, err = NewReleaseProjector(releaseGoalAuthorFixture{}).Project(WithModernPublications(context.Background()), modernSeed(), intent, "hl-1")
	var refused *PublicationProjectionError
	if !errors.As(err, &refused) {
		t.Fatalf("flag on: expected the contract admission to decide, got %v", err)
	}
}
