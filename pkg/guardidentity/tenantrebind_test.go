package guardidentity

import (
	"errors"
	"testing"
)

func TestValidateTenantRebindPairOnlyMovesOneSubjectToItsCanonicalTenant(t *testing.T) {
	// Synthetic Auth0-shaped subject: the guard distinguishes subject identity, not the numeric id.
	const subject = "google-oauth2|1"
	cases := []struct {
		name, from, to, subject, label string
		ok                             bool
	}{
		{"bare subject", subject, "usr:" + subject, subject, "", true},
		{"mapped label", "marcel-personal", "usr:" + subject, subject, "marcel-personal", true},
		{"unmapped label", "marcel-personal", "usr:" + subject, subject, "", false},
		{"label mapped to another value", "marcel-personal", "usr:" + subject, subject, "other", false},
		{"other subject target", subject, "usr:auth0|someone-else", subject, "", false},
		{"canonical source", "usr:" + subject, "usr:" + subject, subject, "", false},
		{"usr source label", "usr:auth0|x", "usr:" + subject, subject, "usr:auth0|x", false},
		{"subject with space", "a b", "usr:a b", "a b", "", false},
		{"empty subject", "", "usr:", "", "", false},
	}
	for _, tc := range cases {
		err := ValidateTenantRebindPair(tc.from, tc.to, tc.subject, tc.label)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrTenantRebindRefused) {
			t.Fatalf("%s: err = %v, want ErrTenantRebindRefused", tc.name, err)
		}
	}
}
