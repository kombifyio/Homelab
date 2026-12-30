package testidentity

import (
	"errors"
	"testing"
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
