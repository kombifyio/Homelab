package appcve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kombifyio/homelab/pkg/containerpackages"
)

// osvStub answers querybatch from a package→IDs table and records from a map.
type osvStub struct {
	hits     map[string][]string
	records  map[string]string
	pages    bool
	endless  bool
	status   int
	failIDs  map[string]bool
	requests atomic.Int32
	batches  atomic.Int32
}

func (s *osvStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if r.URL.Path == "/v1/querybatch" {
		s.batches.Add(1)
		var body struct {
			Queries []struct {
				Package   osvPackage `json:"package"`
				PageToken string     `json:"page_token"`
			} `json:"queries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		type vuln struct {
			ID string `json:"id"`
		}
		type result struct {
			Vulns []vuln `json:"vulns,omitempty"`
			Next  string `json:"next_page_token,omitempty"`
		}
		out := struct {
			Results []result `json:"results"`
		}{}
		for _, q := range body.Queries {
			ids := s.hits[q.Package.Ecosystem+"/"+q.Package.Name]
			res := result{}
			switch {
			case s.endless && len(ids) > 0:
				res.Next = "more"
			case s.pages && len(ids) > 1 && q.PageToken == "":
				res.Vulns, res.Next = []vuln{{ID: ids[0]}}, "page-2"
				out.Results = append(out.Results, res)
				continue
			case s.pages && q.PageToken == "page-2":
				ids = ids[1:]
			}
			for _, id := range ids {
				res.Vulns = append(res.Vulns, vuln{ID: id})
			}
			out.Results = append(out.Results, res)
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/vulns/")
	if s.failIDs[id] {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	record, ok := s.records[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = w.Write([]byte(record))
}

func debianInventory() containerpackages.Inventory {
	return containerpackages.Inventory{Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "12"},
		Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, []containerpackages.Package{
			{Name: "libssl3", Version: "3.0.11-1~deb12u2", Source: "openssl"},
			{Name: "openssl", Version: "3.0.11-1~deb12u2"},
			{Name: "zlib1g", Version: "1:1.2.13.dfsg-1", Source: "zlib", SourceVersion: "1:1.2.13.dfsg-1"},
			{Name: "bash", Version: "5.2.15-2+b2"},
		})}}
}

func newStubAssessor(t *testing.T, stub *osvStub) *Assessor {
	server := httptest.NewServer(stub)
	t.Cleanup(server.Close)
	return NewAssessor(server.Client(), server.URL)
}

func TestAssessReportsCoverageAndHighFindings(t *testing.T) {
	stub := &osvStub{
		hits: map[string][]string{"Debian:12/openssl": {"DEBIAN-CVE-2024-0001", "DEBIAN-CVE-2024-0002"}, "Debian:12/zlib": {"DEBIAN-CVE-2024-0003"}},
		records: map[string]string{
			"DEBIAN-CVE-2024-0001": `{"id":"DEBIAN-CVE-2024-0001","upstream":["CVE-2024-0001"],"severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}],"affected":[{"package":{"ecosystem":"Debian:12","name":"openssl"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"3.0.13-1~deb12u1"}]}]}]}`,
			// Scored only by the upstream CVE record (CVSS v2).
			"DEBIAN-CVE-2024-0002": `{"id":"DEBIAN-CVE-2024-0002","upstream":["CVE-2024-0002"],"affected":[{"package":{"ecosystem":"Debian:12","name":"openssl"},"ranges":[{"type":"ECOSYSTEM","events":[{"fixed":"a"}]},{"type":"ECOSYSTEM","events":[{"fixed":"b"}]}]}]}`,
			"CVE-2024-0002":        `{"id":"CVE-2024-0002","severity":[{"type":"CVSS_V2","score":"AV:N/AC:L/Au:N/C:C/I:C/A:C"}]}`,
			// CVSS v4 only: not computed, so unrated, never harmless.
			"DEBIAN-CVE-2024-0003": `{"id":"DEBIAN-CVE-2024-0003","severity":[{"type":"CVSS_V4","score":"CVSS:4.0/AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:N/SI:N/SA:N"}]}`,
		},
		pages: true,
	}
	got := newStubAssessor(t, stub).Assess(context.Background(), strings.Repeat("a", 64), debianInventory())
	if got.Status != StatusAssessed || len(got.Coverage.Assessed) != 1 || got.Coverage.Assessed[0].Ecosystem != "Debian:12" || got.Coverage.Assessed[0].Packages != 4 {
		t.Fatalf("coverage: %+v", got)
	}
	if got.Counts.Total != 3 || got.Counts.High != 2 || got.Counts.Unrated != 1 {
		t.Fatalf("counts: %+v findings %+v", got.Counts, got.Findings)
	}
	byID := map[string]Finding{}
	for _, f := range got.Findings {
		byID[f.ID] = f
	}
	if f := byID["CVE-2024-0001"]; !f.High || f.CVSS == nil || *f.CVSS != 9.8 || f.FixedVersion != "3.0.13-1~deb12u1" || f.Package != "openssl" {
		t.Errorf("v3 finding: %+v", f)
	}
	if f := byID["CVE-2024-0002"]; !f.High || f.CVSS == nil || *f.CVSS != 10 || f.FixedVersion != "" {
		t.Errorf("v2 finding (or an ambiguous fixed version): %+v", f)
	}
	if f := byID["DEBIAN-CVE-2024-0003"]; f.High || f.Severity != SeverityUnrated {
		t.Errorf("v4-only finding must be unrated: %+v", f)
	}
}

func TestAssessNeverClaimsCleanWithoutCoverage(t *testing.T) {
	stub := &osvStub{}
	assessor := newStubAssessor(t, stub)
	for name, inv := range map[string]containerpackages.Inventory{
		"no package database": {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "12"}},
		"rpm distribution":    {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "rocky", IDLike: "rhel centos fedora", VersionID: "9"}},
		"unreadable dpkg":     {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "12"}, Unreadable: []string{containerpackages.ManagerDpkg}},
		"empty package set":   {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "12"}, Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, nil)}},
		"alpine edge":         {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "alpine", VersionID: "3.24_alpha20260101"}, Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerApk, []containerpackages.Package{{Name: "a", Version: "1"}})}},
		"end of life":         {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "8"}, Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, []containerpackages.Package{{Name: "a", Version: "1"}})}},
		"future release":      {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "15"}, Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, []containerpackages.Package{{Name: "a", Version: "1"}})}},
		"unsupported os":      {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "arch"}, Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, []containerpackages.Package{{Name: "a", Version: "1"}})}},
		"truncated set":       {Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "alpine", VersionID: "3.23.2"}, Sets: []containerpackages.PackageSet{{Manager: containerpackages.ManagerApk, Packages: []containerpackages.Package{{Name: "a", Version: "1"}}, Truncated: true}}},
	} {
		if got := assessor.Assess(context.Background(), "c", inv); got.Status != StatusNotAssessable || got.ReasonCode == "" || len(got.Findings) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if stub.requests.Load() != 0 {
		t.Errorf("a container without coverage queried OSV %d times", stub.requests.Load())
	}
}

func TestAssessFailsClosedOnIncompleteOSVAnswers(t *testing.T) {
	endless := &osvStub{hits: map[string][]string{"Debian:12/openssl": {"X"}}, endless: true}
	if got := newStubAssessor(t, endless).Assess(context.Background(), "c", debianInventory()); got.Status != StatusUnavailable || got.ReasonCode != ReasonOSVIncomplete {
		t.Errorf("endless pages: %+v", got)
	}
	missingRecord := &osvStub{hits: map[string][]string{"Debian:12/openssl": {"NOT-THERE"}}, records: map[string]string{}}
	if got := newStubAssessor(t, missingRecord).Assess(context.Background(), "c", debianInventory()); got.Status != StatusAssessed || got.Counts.Unrated != 1 {
		t.Errorf("a record OSV does not hold must stay an unrated finding: %+v", got)
	}
	failing := &osvStub{status: http.StatusBadGateway}
	assessor := newStubAssessor(t, failing)
	if got := assessor.Assess(context.Background(), "c", debianInventory()); got.Status != StatusUnavailable {
		t.Errorf("5xx: %+v", got)
	}
	if got := assessor.Assess(context.Background(), "c", debianInventory()); got.ReasonCode != ReasonOSVBackoff {
		t.Errorf("an OSV failure must back off: %+v", got)
	}
}

// A caller's cancellation or deadline never backs off the other tenants.
func TestCallerCancellationDoesNotBackOff(t *testing.T) {
	stub := &osvStub{hits: map[string][]string{}, records: map[string]string{}}
	assessor := newStubAssessor(t, stub)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := assessor.Assess(cancelled, "c", debianInventory()); got.Status != StatusUnavailable {
		t.Fatalf("cancelled caller: %+v", got)
	}
	if assessor.inBackoff() {
		t.Fatal("a cancelled caller started the shared backoff")
	}
	if got := assessor.Assess(context.Background(), "c", debianInventory()); got.Status != StatusAssessed || got.Counts.Total != 0 {
		t.Errorf("next caller: %+v", got)
	}
}

func TestCVSSClassification(t *testing.T) {
	for vector, want := range map[string]float64{
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H": 9.8,
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L": 5.3,
		"CVSS:3.0/AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H": 10,
	} {
		if got, ok := scoreSeverity("CVSS_V3", vector); !ok || got != want {
			t.Errorf("%s: %v %v, want %v", vector, got, ok, want)
		}
	}
	for vector, want := range map[string]float64{"AV:N/AC:L/Au:N/C:P/I:P/A:P": 7.5, "AV:N/AC:M/Au:N/C:N/I:P/A:N": 4.3} {
		if got, ok := scoreSeverity("CVSS_V2", vector); !ok || got != want {
			t.Errorf("v2 %s: %v %v, want %v", vector, got, ok, want)
		}
	}
	if _, ok := scoreSeverity("CVSS_V4", "CVSS:4.0/AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:N/SI:N/SA:N"); ok {
		t.Error("a v4 vector must not be scored")
	}
	if severityFromCVSS(6.9) == SeverityHigh || severityFromCVSS(7.0) != SeverityHigh || severityFromLabel("Ubuntu-high") != SeverityUnrated {
		t.Error("the 7.0 threshold or a non-CVSS label is misclassified")
	}
}

func TestEcosystemMappingNeedsAnIndexedRelease(t *testing.T) {
	for _, c := range []struct {
		os      containerpackages.OS
		manager string
		want    string
	}{
		{containerpackages.OS{ID: "debian", VersionID: "12"}, containerpackages.ManagerDpkg, "Debian:12"},
		{containerpackages.OS{ID: "debian", VersionID: "11"}, containerpackages.ManagerDpkg, ""},
		{containerpackages.OS{ID: "debian", VersionID: "12.4"}, containerpackages.ManagerDpkg, ""},
		{containerpackages.OS{ID: "ubuntu", VersionID: "24.04", LTS: true}, containerpackages.ManagerDpkg, "Ubuntu:24.04:LTS"},
		{containerpackages.OS{ID: "ubuntu", VersionID: "25.04"}, containerpackages.ManagerDpkg, ""},
		{containerpackages.OS{ID: "ubuntu", VersionID: "16.04", LTS: true}, containerpackages.ManagerDpkg, ""},
		{containerpackages.OS{ID: "alpine", VersionID: "3.23.2"}, containerpackages.ManagerApk, "Alpine:v3.23"},
		{containerpackages.OS{ID: "alpine", VersionID: "3.21.10"}, containerpackages.ManagerApk, ""},
		{containerpackages.OS{ID: "alpine", VersionID: "3.23_alpha20250101"}, containerpackages.ManagerApk, ""},
		{containerpackages.OS{ID: "alpine", VersionID: "3.23.2"}, containerpackages.ManagerDpkg, ""},
		{containerpackages.OS{ID: "debian"}, containerpackages.ManagerDpkg, ""},
	} {
		if got := Ecosystem(c.os, c.manager); got != c.want {
			t.Errorf("%+v %s: %q want %q", c.os, c.manager, got, c.want)
		}
	}
	got := NewAssessor(nil, "http://127.0.0.1:1").Assess(context.Background(), "c", containerpackages.Inventory{Schema: containerpackages.Schema,
		OS: containerpackages.OS{ID: "alpine", VersionID: "3.21.10"}, Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerApk, []containerpackages.Package{{Name: "a", Version: "1"}})}})
	if got.Status != StatusNotAssessable || got.ReasonCode != ReasonReleaseNotIndexed {
		t.Errorf("a release OSV does not index: %+v", got)
	}
}

// A failed lookup of the CVE record that scores an advisory makes the whole
// assessment unavailable, never an unrated finding.
func TestUpstreamLookupFailureIsUnavailable(t *testing.T) {
	stub := &osvStub{hits: map[string][]string{"Debian:12/openssl": {"DEBIAN-CVE-2024-0009"}},
		records: map[string]string{"DEBIAN-CVE-2024-0009": `{"id":"DEBIAN-CVE-2024-0009","upstream":["CVE-2024-0009"]}`}, failIDs: map[string]bool{"CVE-2024-0009": true}}
	if got := newStubAssessor(t, stub).Assess(context.Background(), "c", debianInventory()); got.Status != StatusUnavailable || len(got.Findings) != 0 || got.Counts.Total != 0 {
		t.Errorf("upstream failure: %+v", got)
	}
}

// More than 500 source packages are asked in more than one batch, and one
// vulnerability reached through several advisories keeps the most severe.
func TestBatchingAndMostSevereAdvisory(t *testing.T) {
	var packages []containerpackages.Package
	for i := range 620 {
		packages = append(packages, containerpackages.Package{Name: fmt.Sprintf("p%03d", i), Version: "1"})
	}
	inv := containerpackages.Inventory{Schema: containerpackages.Schema, OS: containerpackages.OS{ID: "debian", VersionID: "12"},
		Sets: []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, packages)}}
	stub := &osvStub{hits: map[string][]string{"Debian:12/p001": {"A-1"}, "Debian:12/p610": {"A-2"}}, records: map[string]string{
		"A-1": `{"id":"A-1","aliases":["CVE-2024-1"],"severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L"}]}`,
		"A-2": `{"id":"A-2","aliases":["CVE-2024-1"],"severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}]}`,
	}}
	got := newStubAssessor(t, stub).Assess(context.Background(), "c", inv)
	if stub.batches.Load() != 2 || got.Status != StatusAssessed || got.Counts.Total != 1 || got.Counts.High != 1 || got.Findings[0].AdvisoryID != "A-2" {
		t.Errorf("batches %d, assessment %+v", stub.batches.Load(), got)
	}
}

// Derivatives that declare Debian or Ubuntu only through ID_LIKE are not
// mapped to those releases, and a set whose database is also reported
// unreadable is never assessed in part.
func TestDerivativesAndUnreadableSets(t *testing.T) {
	assessor := NewAssessor(nil, "http://127.0.0.1:1")
	set := []containerpackages.PackageSet{containerpackages.NewSet(containerpackages.ManagerDpkg, []containerpackages.Package{{Name: "a", Version: "1"}})}
	for _, osInfo := range []containerpackages.OS{
		{ID: "raspbian", IDLike: "debian", VersionID: "12"},
		{ID: "linuxmint", IDLike: "ubuntu debian", VersionID: "22"},
		{ID: "pop", IDLike: "ubuntu debian", VersionID: "24.04"},
	} {
		got := assessor.Assess(context.Background(), "c", containerpackages.Inventory{Schema: containerpackages.Schema, OS: osInfo, Sets: set})
		if got.Status != StatusNotAssessable || got.ReasonCode != ReasonUnsupportedOS {
			t.Errorf("%s: %+v", osInfo.ID, got)
		}
	}
	got := assessor.Assess(context.Background(), "c", containerpackages.Inventory{Schema: containerpackages.Schema,
		OS: containerpackages.OS{ID: "debian", VersionID: "12"}, Sets: set, Unreadable: []string{containerpackages.ManagerDpkg}})
	if got.Status != StatusNotAssessable || len(got.Coverage.Assessed) != 0 {
		t.Errorf("unreadable set assessed: %+v", got)
	}
}
