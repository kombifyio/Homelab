package unifier

import (
	"testing"

	"cuelang.org/go/cue"
	"github.com/kombifyio/homelab/pkg/core"
)

func TestNetworkVPNAdmission(t *testing.T) {
	engine, err := New()
	if err != nil {
		t.Fatal(err)
	}
	schema := engine.schema.LookupPath(cue.ParsePath("#NetworkConfig"))
	if err := schema.Err(); err != nil {
		t.Fatal(err)
	}
	validator := NewPreValidator(engine.ctx, engine.schema)
	for _, tc := range []struct {
		vpn   string
		valid bool
	}{
		{"pangolin", true},
		{"tailscale", true},
		{"wireguard", true},
		{"headscale", true},
		{"none", true},
		{"", false},
		{"unknown-vpn", false},
		{"Pangolin", false},
	} {
		t.Run(tc.vpn, func(t *testing.T) {
			value := schema.Unify(engine.ctx.Encode(map[string]string{"vpn": tc.vpn}))
			if err := value.Validate(cue.Concrete(true)); (err == nil) != tc.valid {
				t.Errorf("CUE VPN %q: error = %v, want valid = %v", tc.vpn, err, tc.valid)
			}
			// An omitted/empty Go VPN is optional; explicit empty CUE input is invalid.
			wantPreValid := tc.valid || tc.vpn == ""
			result, err := validator.ValidateSchema(&core.KombinationSpec{
				Name:    "vpn-admission",
				Network: core.NetworkSpec{VPN: tc.vpn},
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.Valid != wantPreValid {
				t.Errorf("pre-validation VPN %q: errors = %v, want valid = %v", tc.vpn, result.Errors, wantPreValid)
			}
		})
	}
	t.Run("pangolin_network_defaults", func(t *testing.T) {
		resolved := engine.applyNetworkDefaults(core.NetworkSpec{VPN: "pangolin"})
		if resolved.VPNType != "pangolin" {
			t.Fatalf("VPNType = %q, want pangolin", resolved.VPNType)
		}
		if resolved.Subnet != "100.89.128.0/20" || resolved.Gateway != "100.89.128.1" {
			t.Fatalf("pangolin defaults = (%q, %q), want (100.89.128.0/20, 100.89.128.1)", resolved.Subnet, resolved.Gateway)
		}
	})
}
