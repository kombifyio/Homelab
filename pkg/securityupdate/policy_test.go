package securityupdate

import (
	"errors"
	"reflect"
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

// Once a tier is approved, a node without fresh evidence stays unknown and
// is still refused (CONSTITUTION.md rule 20).
func TestApprovedTierStillRefusesUnknownNode(t *testing.T) {
	legalApprovals[AutomaticCheckedFixes] = "D-test"
	t.Cleanup(func() { delete(legalApprovals, AutomaticCheckedFixes) })
	if err := AuthorizeRemoteAction(RemoteActionRequest{Tier: AutomaticCheckedFixes}); RefusalReason(err) != ReasonNodeUnknown {
		t.Fatalf("unknown node admitted or wrong reason: %v", err)
	}
	if err := AuthorizeRemoteAction(RemoteActionRequest{Tier: AutomaticCheckedFixes, NodeObserved: true}); err != nil {
		t.Fatalf("approved tier on an observed node refused: %v", err)
	}
	legalApprovals[BreakGlass] = "D-test"
	t.Cleanup(func() { delete(legalApprovals, BreakGlass) })
	if err := AuthorizeRemoteAction(RemoteActionRequest{Tier: BreakGlass, NodeObserved: true}); RefusalReason(err) != ReasonTierNotSelectable {
		t.Fatalf("a tier that is not offered was admitted: %v", err)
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

// The reviewed declaration is the only way an approval is consumed: the
// shipped file records nothing, a valid row activates its tier, and anything
// malformed approves nothing.
func TestParseLegalApprovals(t *testing.T) {
	const recorded = `{"schema":"homelab.security-update-legal-approvals/v1","approvals":{"automatic_checked_fixes":"D-2027-01-15-02"}}`
	cases := []struct {
		name    string
		raw     string
		want    map[Tier]string
		wantErr bool
	}{
		{"shipped declaration records nothing", string(legalApprovalDeclaration), map[Tier]string{}, false},
		{"recorded approval", recorded, map[Tier]string{AutomaticCheckedFixes: "D-2027-01-15-02"}, false},
		{"wrong schema", `{"schema":"homelab.security-update-legal-approvals/v2","approvals":{}}`, map[Tier]string{}, true},
		{"unknown tier", `{"schema":"homelab.security-update-legal-approvals/v1","approvals":{"automatic":"D-2027-01-15-02"}}`, map[Tier]string{}, true},
		{"malformed row", `{"schema":"homelab.security-update-legal-approvals/v1","approvals":{"automatic_checked_fixes":"approved"}}`, map[Tier]string{}, true},
		{"unknown field", `{"schema":"homelab.security-update-legal-approvals/v1","approvals":{},"extra":true}`, map[Tier]string{}, true},
		{"trailing data", recorded + `{}`, map[Tier]string{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseLegalApprovals([]byte(c.raw))
			if (err != nil) != c.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, c.wantErr)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("approvals = %v, want %v", got, c.want)
			}
		})
	}
}

// A recorded approval read from the declaration reaches the guard and
// activates its tier on an observed node.
func TestRecordedApprovalActivatesTheTier(t *testing.T) {
	approvals, err := parseLegalApprovals([]byte(`{"schema":"homelab.security-update-legal-approvals/v1","approvals":{"automatic_checked_fixes":"D-2027-01-15-02"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	previous := legalApprovals
	legalApprovals = approvals
	t.Cleanup(func() { legalApprovals = previous })
	if err := AuthorizeRemoteAction(RemoteActionRequest{Tier: AutomaticCheckedFixes, NodeObserved: true}); err != nil {
		t.Fatalf("recorded approval did not activate its tier: %v", err)
	}
}
