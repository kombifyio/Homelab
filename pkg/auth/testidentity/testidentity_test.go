package testidentity

import (
	"errors"
	"testing"

	"github.com/kombifyio/homelab/pkg/demoguard"
)

func TestAdmitKeepsTestIdentitiesAndRealTenantsApart(t *testing.T) {
	t.Setenv(EnvSubjects, " auth0|tester , auth0|second")
	t.Setenv(EnvFixtureSubject, "auth0|fixture")

	for _, tc := range []struct {
		name, subject, tenant string
		refused               bool
	}{
		{"test subject in its owner tenant", "auth0|tester", "usr:auth0|tester", false},
		{"test subject in a naked subject tenant", "auth0|tester", "auth0|tester", true},
		{"test subject in a server test tenant", "auth0|tester", "test:journey", false},
		{"fixture subject in its owner tenant", "auth0|fixture", "usr:auth0|fixture", false},
		{"test subject in another test identity's tenant", "auth0|tester", "usr:auth0|second", false},
		{"test subject in a real organization", "auth0|tester", "org_real", true},
		{"test subject in a real owner tenant", "auth0|tester", "usr:auth0|real", true},
		{"real subject in a test owner tenant", "auth0|real", "usr:auth0|tester", true},
		{"real subject in a server test tenant", "auth0|real", "test:journey", true},
		{"real subject in its own tenant", "auth0|real", "usr:auth0|real", false},
		{"real subject in an organization", "auth0|real", "org_real", false},
		{"no tenant carries no authority", "auth0|tester", "", false},
	} {
		err := Admit(tc.subject, tc.tenant)
		if tc.refused != errors.Is(err, ErrTenantBoundary) {
			t.Fatalf("%s: Admit(%q, %q) = %v, refused want %v", tc.name, tc.subject, tc.tenant, err, tc.refused)
		}
	}
}

func TestPublicDemoIdentitiesStayInTheDemoTenant(t *testing.T) {
	t.Setenv(EnvSubjects, "")
	t.Setenv(EnvFixtureSubject, "")
	t.Setenv(demoguard.EnvDemoUserIDs, "auth0|demo-visitor")
	t.Setenv(demoguard.EnvDemoTenantID, "usr:auth0|demo-visitor")

	for _, tc := range []struct {
		name, subject, tenant string
		refused               bool
	}{
		{"demo principal in the demo tenant", "auth0|demo-visitor", "usr:auth0|demo-visitor", false},
		{"demo tenant owner in the demo tenant", "usr:auth0|demo-visitor", "usr:auth0|demo-visitor", false},
		{"demo principal in a real organization", "auth0|demo-visitor", "org_real", true},
		{"real subject in the demo tenant", "auth0|real", "usr:auth0|demo-visitor", true},
	} {
		err := Admit(tc.subject, tc.tenant)
		if tc.refused != errors.Is(err, ErrTenantBoundary) {
			t.Fatalf("%s: Admit(%q, %q) = %v, refused want %v", tc.name, tc.subject, tc.tenant, err, tc.refused)
		}
	}
}

func TestNoConfiguredSubjectsStillGuardsTheTestNamespace(t *testing.T) {
	t.Setenv(EnvSubjects, "")
	t.Setenv(EnvFixtureSubject, "")
	if err := Admit("auth0|real", "test:journey"); !errors.Is(err, ErrTenantBoundary) {
		t.Fatalf("a real subject entered the server test namespace: %v", err)
	}
	if err := Admit("auth0|real", "usr:auth0|real"); err != nil {
		t.Fatalf("a real subject was refused its own tenant: %v", err)
	}
}

func TestOwnerTenant(t *testing.T) {
	if got := OwnerTenant(" auth0|tester "); got != "usr:auth0|tester" {
		t.Fatalf("OwnerTenant = %q", got)
	}
	if OwnerTenant(" ") != "" {
		t.Fatal("an empty subject has no owner tenant")
	}
}

func TestOnlyANamedTestIdentityInItsTestTenantIsAFixtureCaller(t *testing.T) {
	t.Setenv(EnvSubjects, "auth0|tester,auth0|second,auth0|demo-visitor")
	t.Setenv(EnvFixtureSubject, "auth0|fixture")
	t.Setenv(demoguard.EnvDemoUserIDs, "auth0|demo-visitor")
	t.Setenv(demoguard.EnvDemoTenantID, "usr:auth0|demo-visitor")

	for _, tc := range []struct {
		name, subject, tenant string
		fixture               bool
	}{
		{"named test subject in its owner tenant", "auth0|tester", "usr:auth0|tester", true},
		{"fixture subject in its owner tenant", "auth0|fixture", "usr:auth0|fixture", true},
		{"named test subject in a server test tenant", "auth0|tester", "test:journey", true},
		{"named test subject in another test identity's tenant", "auth0|tester", "usr:auth0|second", false},
		{"named test subject in a real organization", "auth0|tester", "org_real", false},
		{"named test subject in a real owner tenant", "auth0|tester", "usr:auth0|real", false},
		{"real subject in its own tenant", "auth0|real", "usr:auth0|real", false},
		{"real subject in a server test tenant", "auth0|real", "test:journey", false},
		{"demo identity in the demo tenant, even when named", "auth0|demo-visitor", "usr:auth0|demo-visitor", false},
		{"named test subject in the demo tenant", "auth0|tester", "usr:auth0|demo-visitor", false},
		{"no tenant", "auth0|tester", "", false},
		{"no subject", "", "usr:auth0|tester", false},
	} {
		if got := IsFixtureCaller(tc.subject, tc.tenant); got != tc.fixture {
			t.Fatalf("%s: IsFixtureCaller(%q, %q) = %v, want %v", tc.name, tc.subject, tc.tenant, got, tc.fixture)
		}
	}
}

func TestEachDemoExclusionHoldsOnItsOwn(t *testing.T) {
	t.Setenv(EnvSubjects, "auth0|tester,auth0|demo-visitor")
	t.Setenv(EnvFixtureSubject, "")
	t.Setenv(demoguard.EnvDemoUserIDs, "auth0|demo-visitor")
	t.Setenv(demoguard.EnvDemoTenantID, "test:demo")

	if IsFixtureCaller("auth0|demo-visitor", "test:journey") {
		t.Fatal("a named demo subject in a server test tenant is a fixture caller")
	}
	if IsFixtureCaller("auth0|tester", "test:demo") {
		t.Fatal("a named test subject in a demo tenant inside the test namespace is a fixture caller")
	}
	if !IsFixtureCaller("auth0|tester", "test:journey") {
		t.Fatal("a named test subject in a server test tenant is not a fixture caller")
	}
}

func TestNoNamedSubjectsAdmitNoFixtureCaller(t *testing.T) {
	t.Setenv(EnvSubjects, "")
	t.Setenv(EnvFixtureSubject, "")
	if IsFixtureCaller("auth0|tester", "test:journey") || IsFixtureCaller("auth0|tester", "usr:auth0|tester") {
		t.Fatal("a deployment that names no test subject admitted a fixture caller")
	}
}

func TestSubjectsAcceptTheJSONDeploymentForm(t *testing.T) {
	t.Setenv(EnvFixtureSubject, "")
	for _, raw := range []string{`["auth0|tester", " auth0|second "]`, "auth0|tester, auth0|second"} {
		t.Setenv(EnvSubjects, raw)
		if !IsTestSubject("auth0|tester") || !IsTestSubject("auth0|second") || IsTestSubject(`["auth0|tester"`) {
			t.Fatalf("%s: configured test subjects were not parsed: %v", raw, Subjects())
		}
	}
}
