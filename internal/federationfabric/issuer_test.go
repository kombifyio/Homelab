package federationfabric

import (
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
