package securityupdate

import (
	"errors"
	"testing"
)

// No tier carries a recorded legal approval yet (platform-d298i3): every
// remote security action is refused, on connected and unknown nodes alike.
func TestNoRemoteSecurityActionWithoutLegalApproval(t *testing.T) {
	if len(legalApprovals) != 0 {
		t.Fatalf("legal approvals recorded before the decision row exists: %v", legalApprovals)
	}
	want := map[Tier]string{
		Off:                   ReasonTierGrantsNoAction,
		AdvisoryOnly:          ReasonTierGrantsNoAction,
		AutomaticCheckedFixes: ReasonTierNotLegallyApproved,
		OptOutCVSS7:           ReasonTierNotSelectable,
		BreakGlass:            ReasonTierNotSelectable,
		"":                    ReasonTierUnknown,
		"automatic":           ReasonTierUnknown,
	}
	for tier, reason := range want {
		for _, observed := range []bool{true, false} {
			err := AuthorizeRemoteAction(RemoteActionRequest{Tier: tier, NodeObserved: observed})
			if !errors.Is(err, ErrRemoteActionRefused) || RefusalReason(err) != reason {
				t.Errorf("tier %q observed=%v: got %v, want refusal %s", tier, observed, err, reason)
			}
		}
	}
}

// A missing, invalid or not-offered stored tier reads as off; modelled tiers
// cannot be chosen.
func TestPolicyFailsClosed(t *testing.T) {
	if got := Effective("", ""); got != Off {
		t.Fatalf("no policy: %q", got)
	}
	if got := Effective("automatic_checked_fixes", "break_glass"); got != Off {
		t.Fatalf("not-offered override: %q", got)
	}
	if got := Effective("advisory_only", ""); got != AdvisoryOnly {
		t.Fatalf("tenant default ignored: %q", got)
	}
	for _, value := range []string{"opt_out_cvss7", "break_glass", "", "inherit", "OFF"} {
		if _, err := ParseSelectable(value); err == nil {
			t.Errorf("%q was selectable", value)
		}
	}
}
