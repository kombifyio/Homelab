package federationfabric

import (
	"net/netip"
	"testing"
)

const testRequirement = `{"apiVersion":"stackkit.federation-link-requirement/v1","kind":"FederationLinkRequirement","stackId":"family-lab",` +
	`"homeSiteRefs":["home"],"cloudSiteRefs":["cloud"],"targetNodes":[{"siteRef":"cloud","nodeRef":"cloud-edge"},{"siteRef":"home","nodeRef":"home-main"}]}`

func validRequest() IssueRequest {
	return IssueRequest{
		TenantID: "tenant-a", StackID: "stack-1", SpecStackID: "family-lab",
		Requirement: []byte(testRequirement), StackKitsVersion: "v0.67.0",
	}
}

// Issue refuses every input it cannot author a correct binding from.
func TestIssueRefusesIncompleteOrMismatchedInputs(t *testing.T) {
	cases := map[string]func(*IssueRequest){
		"requirement of another stack": func(r *IssueRequest) { r.SpecStackID = "other-lab" },
		"no committed stack":           func(r *IssueRequest) { r.SpecStackID = "" },
		"same node for Home and Cloud": func(r *IssueRequest) {
			r.Requirement = []byte(`{"stackId":"family-lab","homeSiteRefs":["home"],"cloudSiteRefs":["cloud"],"targetNodes":[{"siteRef":"cloud","nodeRef":"main"},{"siteRef":"home","nodeRef":"main"}]}`)
		},
		"two Cloud sites": func(r *IssueRequest) {
			r.Requirement = []byte(`{"stackId":"family-lab","homeSiteRefs":["home"],"cloudSiteRefs":["cloud","cloud-2"],"targetNodes":[{"siteRef":"cloud","nodeRef":"a"},{"siteRef":"home","nodeRef":"b"}]}`)
		},
		"same site for Home and Cloud": func(r *IssueRequest) {
			r.Requirement = []byte(`{"stackId":"family-lab","homeSiteRefs":["home"],"cloudSiteRefs":["home"],"targetNodes":[{"siteRef":"home","nodeRef":"a"},{"siteRef":"home","nodeRef":"b"}]}`)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			request := validRequest()
			mutate(&request)
			if binding, err := NewIssuer().Issue(request); err == nil || binding.JSON != nil {
				t.Fatal("issuing accepted an input it must refuse")
			}
		})
	}
}

// Tunnel addresses lie in the contract range, form one /30 per stack and
// are stable for a stack.
func TestTunnelAddressesStayInTheContractRange(t *testing.T) {
	seen := map[string]bool{}
	for _, stack := range []string{"stack-1", "stack-2", "stack-3", "stack-4"} {
		home, cloud := TunnelAddresses("tenant-a", stack)
		homeAddr, cloudAddr := netip.MustParseAddr(home), netip.MustParseAddr(cloud)
		if !tunnelPrefix.Contains(homeAddr) || !tunnelPrefix.Contains(cloudAddr) || homeAddr.Next() != cloudAddr || homeAddr.As4()[3]%4 != 1 {
			t.Fatalf("%s: %s/%s are not .1/.2 of a /30 in %s", stack, home, cloud, tunnelPrefix)
		}
		if again, _ := TunnelAddresses("tenant-a", stack); again != home {
			t.Fatalf("%s: addresses are not stable", stack)
		}
		seen[home] = true
	}
	if len(seen) < 2 {
		t.Fatal("different stacks all received the same block")
	}
}
