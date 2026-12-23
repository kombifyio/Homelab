// Package appcve assesses the operating-system packages of a stacked own
// application's container against OSV (osv.dev) for the owner who chose
// security observability. Every result carries its coverage: which package
// sets were assessed. A container whose packages could not be read is not
// assessable, never clean, and an advisory without a computable score is
// unrated, never harmless.
package appcve

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/containerpackages"
)

// AssessmentSchema names the persisted assessment document.
const AssessmentSchema = "homelab.container-package-assessment/v1"

// Assessment statuses.
const (
	// StatusAssessed: at least one package set was assessed in full.
	StatusAssessed = "assessed"
	// StatusNotAssessable: no package set of the container could be read or
	// mapped to an advisory ecosystem; nothing is claimed.
	StatusNotAssessable = "not_assessable"
	// StatusUnavailable: the advisory source did not answer in full; nothing
	// is claimed.
	StatusUnavailable = "unavailable"
)

// Reasons a package set or a container is not assessed.
const (
	ReasonNoPackageDatabase = "no_package_database"
	ReasonUnsupportedOS     = "unsupported_os"
	// ReasonReleaseNotIndexed: a Debian, Ubuntu or Alpine release OSV does not
	// index (end of life, testing, edge, pre-release).
	ReasonReleaseNotIndexed = "release_not_indexed"
	ReasonRPM               = "rpm_not_supported"
	ReasonUnreadable        = "package_database_unreadable"
	ReasonTruncated         = "package_set_truncated"
	ReasonOSVUnavailable    = "osv_unavailable"
	ReasonOSVBackoff        = "osv_backoff"
	ReasonOSVIncomplete     = "osv_incomplete"
)

const (
	maxFindings        = 100
	osvBatchSize       = 500
	maxPagesPerQuery   = 10
	osvCallTimeout     = 20 * time.Second
	osvResponseLimit   = 16 << 20
	recordCacheTTL     = 24 * time.Hour
	maxCachedRecords   = 20000
	osvBackoffDuration = 15 * time.Minute
	recordFetchWorkers = 4
	defaultOSVBaseURL  = "https://api.osv.dev"
)

// CoveredSet is one package set that was assessed.
type CoveredSet struct {
	Manager   string `json:"manager"`
	Ecosystem string `json:"ecosystem"`
	Packages  int    `json:"packages"`
}

// Coverage says what an assessment looked at.
type Coverage struct {
	OS          string       `json:"os,omitempty"`
	Assessed    []CoveredSet `json:"assessed"`
	NotAssessed []string     `json:"not_assessed,omitempty"`
}

// Finding is one known vulnerability of an installed package.
type Finding struct {
	// ID is the CVE the advisory names when it names one, else its own ID; one
	// vulnerability is one finding however many packages it reaches.
	ID           string   `json:"id"`
	AdvisoryID   string   `json:"advisory_id"`
	Package      string   `json:"package"`
	Installed    string   `json:"installed"`
	FixedVersion string   `json:"fixed_version,omitempty"`
	Severity     string   `json:"severity"`
	CVSS         *float64 `json:"cvss,omitempty"`
	High         bool     `json:"high"`
	URL          string   `json:"url"`
}

// Counts summarize all findings, including those beyond the stored bound.
type Counts struct {
	Total   int `json:"total"`
	High    int `json:"high"`
	Unrated int `json:"unrated"`
}

// Assessment is the result of one container assessment.
type Assessment struct {
	Schema      string    `json:"schema"`
	Status      string    `json:"status"`
	ReasonCode  string    `json:"reason_code,omitempty"`
	ContainerID string    `json:"container_id"`
	Coverage    Coverage  `json:"coverage"`
	Counts      Counts    `json:"counts"`
	Findings    []Finding `json:"findings"`
	AssessedAt  time.Time `json:"assessed_at"`
}

//go:embed osv_indexed_releases.json
var indexedReleasesJSON []byte

// indexedReleases is the list of distribution releases OSV indexes and their
// distribution still supports (osv_indexed_releases.json, maintained with
// `mise run osv:releases:probe`). Only these are assessed.
var indexedReleases = func() map[string]bool {
	var doc struct {
		Schema     string   `json:"schema"`
		Ecosystems []string `json:"ecosystems"`
	}
	if err := json.Unmarshal(indexedReleasesJSON, &doc); err != nil || doc.Schema != "homelab.osv-indexed-releases/v1" {
		panic("appcve: osv_indexed_releases.json is invalid")
	}
	out := map[string]bool{}
	for _, ecosystem := range doc.Ecosystems {
		out[ecosystem] = true
	}
	return out
}()

var (
	debianVersion = regexp.MustCompile(`^[0-9]{1,3}$`)
	ubuntuVersion = regexp.MustCompile(`^[0-9]{2}\.[0-9]{2}$`)
	alpineVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)(?:\.[0-9]+)?$`)
)

// releaseEcosystem spells the OSV ecosystem of a distribution release from
// strictly numeric os-release values, or "" for anything else (a testing or
// edge branch, a pre-release, an unknown family).
func releaseEcosystem(osInfo containerpackages.OS, manager string) string {
	switch {
	case manager == containerpackages.ManagerDpkg && osInfo.ID == "debian" && debianVersion.MatchString(osInfo.VersionID):
		return "Debian:" + osInfo.VersionID
	case manager == containerpackages.ManagerDpkg && osInfo.ID == "ubuntu" && ubuntuVersion.MatchString(osInfo.VersionID):
		if osInfo.LTS {
			return "Ubuntu:" + osInfo.VersionID + ":LTS"
		}
		return "Ubuntu:" + osInfo.VersionID
	case manager == containerpackages.ManagerApk && osInfo.ID == "alpine":
		if m := alpineVersion.FindStringSubmatch(osInfo.VersionID); m != nil {
			return "Alpine:v" + m[1] + "." + m[2]
		}
	}
	return ""
}

// Ecosystem is the OSV ecosystem of a package set when OSV indexes that
// release, else "".
func Ecosystem(osInfo containerpackages.OS, manager string) string {
	if ecosystem := releaseEcosystem(osInfo, manager); indexedReleases[ecosystem] {
		return ecosystem
	}
	return ""
}

func knownFamily(osInfo containerpackages.OS, manager string) bool {
	return (manager == containerpackages.ManagerDpkg && (osInfo.ID == "debian" || osInfo.ID == "ubuntu")) ||
		(manager == containerpackages.ManagerApk && osInfo.ID == "alpine")
}

var rpmDistributions = []string{"fedora", "rhel", "centos", "rocky", "almalinux", "amzn", "ol", "opensuse", "sles", "mariner", "azurelinux"}

func isRPMDistribution(osInfo containerpackages.OS) bool {
	for _, id := range append([]string{osInfo.ID}, strings.Fields(osInfo.IDLike)...) {
		for _, rpm := range rpmDistributions {
			if id == rpm || strings.HasPrefix(id, rpm+"-") {
				return true
			}
		}
	}
	return false
}

// Assessor queries OSV. It is safe for concurrent use; its record cache and
// backoff are shared by every caller, and only OSV's own failures (an error
// answer, a transport error outside the caller's deadline) start a backoff.
type Assessor struct {
	client  *http.Client
	baseURL string
	now     func() time.Time

	mu           sync.Mutex
	cache        map[string]cachedRecord
	backoffUntil time.Time
}

type cachedRecord struct {
	record  osvRecord
	missing bool
	at      time.Time
}

// NewAssessor returns an assessor for baseURL ("" is api.osv.dev).
func NewAssessor(client *http.Client, baseURL string) *Assessor {
	if client == nil {
		client = &http.Client{Timeout: osvCallTimeout}
	}
	if baseURL == "" {
		baseURL = defaultOSVBaseURL
	}
	return &Assessor{client: client, baseURL: strings.TrimRight(baseURL, "/"), now: time.Now, cache: map[string]cachedRecord{}}
}

type osvQuery struct {
	Package   osvPackage `json:"package"`
	Version   string     `json:"version"`
	PageToken string     `json:"page_token,omitempty"`
}

type osvPackage struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

type osvSeverity struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

type osvRecord struct {
	ID       string        `json:"id"`
	Aliases  []string      `json:"aliases"`
	Upstream []string      `json:"upstream"`
	Severity []osvSeverity `json:"severity"`
	Affected []struct {
		Package  osvPackage    `json:"package"`
		Severity []osvSeverity `json:"severity"`
		Ranges   []struct {
			Type   string `json:"type"`
			Events []struct {
				Fixed string `json:"fixed"`
			} `json:"events"`
		} `json:"ranges"`
	} `json:"affected"`
	DatabaseSpecific struct {
		Severity any `json:"severity"`
	} `json:"database_specific"`
}

type query struct {
	ecosystem, name, version, installed, display string
}

// Assess evaluates one container inventory.
func (a *Assessor) Assess(ctx context.Context, containerID string, inv containerpackages.Inventory) Assessment {
	out := Assessment{Schema: AssessmentSchema, ContainerID: containerID, Findings: []Finding{}, AssessedAt: a.now().UTC(),
		Coverage: Coverage{Assessed: []CoveredSet{}, OS: strings.TrimSpace(inv.OS.ID + " " + inv.OS.VersionID)}}
	queries := planQueries(inv, &out.Coverage)
	if len(out.Coverage.Assessed) == 0 {
		out.Status, out.ReasonCode = StatusNotAssessable, ReasonNoPackageDatabase
		if len(out.Coverage.NotAssessed) > 0 {
			_, out.ReasonCode, _ = strings.Cut(out.Coverage.NotAssessed[0], ":")
		}
		return out
	}
	if a.inBackoff() {
		out.Status, out.ReasonCode = StatusUnavailable, ReasonOSVBackoff
		return out
	}
	hits, err := a.queryAll(ctx, queries)
	if err != nil {
		out.Status, out.ReasonCode = StatusUnavailable, reasonFor(err)
		return out
	}
	ids := make([]string, 0, len(hits))
	for id := range hits {
		ids = append(ids, id)
	}
	records, err := a.fetchRecords(ctx, ids)
	if err != nil {
		out.Status, out.ReasonCode = StatusUnavailable, reasonFor(err)
		return out
	}
	if err := a.collectFindings(ctx, &out, hits, records); err != nil {
		out.Status, out.ReasonCode, out.Findings, out.Counts = StatusUnavailable, reasonFor(err), []Finding{}, Counts{}
		return out
	}
	out.Status = StatusAssessed
	return out
}

// planQueries records the coverage of an inventory and returns one query per
// source package of every set that maps to an advisory ecosystem in full.
func planQueries(inv containerpackages.Inventory, coverage *Coverage) []query {
	var queries []query
	for _, manager := range inv.Unreadable {
		coverage.NotAssessed = append(coverage.NotAssessed, manager+":"+ReasonUnreadable)
	}
	unreadable := map[string]bool{}
	for _, manager := range inv.Unreadable {
		unreadable[manager] = true
	}
	for _, set := range inv.Sets {
		if unreadable[set.Manager] {
			// A database also reported unreadable is never assessed in part.
			continue
		}
		ecosystem := Ecosystem(inv.OS, set.Manager)
		switch {
		case ecosystem == "" && knownFamily(inv.OS, set.Manager):
			coverage.NotAssessed = append(coverage.NotAssessed, set.Manager+":"+ReasonReleaseNotIndexed)
			continue
		case ecosystem == "":
			coverage.NotAssessed = append(coverage.NotAssessed, set.Manager+":"+ReasonUnsupportedOS)
			continue
		case len(set.Packages) == 0:
			// A database that yielded no package proves nothing.
			coverage.NotAssessed = append(coverage.NotAssessed, set.Manager+":"+ReasonNoPackageDatabase)
			continue
		case set.Truncated:
			coverage.NotAssessed = append(coverage.NotAssessed, set.Manager+":"+ReasonTruncated)
			continue
		}
		coverage.Assessed = append(coverage.Assessed, CoveredSet{Manager: set.Manager, Ecosystem: ecosystem, Packages: len(set.Packages)})
		seen := map[string]bool{}
		for _, p := range set.Packages {
			// Debian and Alpine publish advisories per source package.
			name, version := firstNonEmpty(p.Source, p.Name), firstNonEmpty(p.SourceVersion, p.Version)
			if key := name + "\x00" + version; !seen[key] {
				seen[key] = true
				queries = append(queries, query{ecosystem: ecosystem, name: name, version: version, installed: p.Version, display: name})
			}
		}
	}
	if isRPMDistribution(inv.OS) {
		coverage.NotAssessed = append(coverage.NotAssessed, "rpm:"+ReasonRPM)
	}
	return queries
}

// collectFindings turns the matched advisories into one finding per
// vulnerability, counts all of them and keeps the most severe.
func (a *Assessor) collectFindings(ctx context.Context, out *Assessment, hits map[string]query, records map[string]osvRecord) error {
	byVulnerability := map[string]Finding{}
	ids := make([]string, 0, len(hits))
	for id := range hits {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		q := hits[id]
		record := records[id]
		finding := Finding{ID: canonicalID(record, id), AdvisoryID: id, Package: q.display, Installed: q.installed,
			FixedVersion: fixedVersion(record, q.ecosystem, q.name), URL: "https://osv.dev/vulnerability/" + url.PathEscape(id)}
		var err error
		if finding.CVSS, finding.Severity, err = a.severityOf(ctx, record); err != nil {
			return err
		}
		finding.High = finding.Severity == SeverityHigh || finding.Severity == SeverityCritical
		// One vulnerability, one finding: keep the most severe advisory (ids
		// are visited in order, so ties resolve the same way every time).
		if prior, ok := byVulnerability[finding.ID]; ok && !moreSevere(finding, prior) {
			continue
		}
		byVulnerability[finding.ID] = finding
	}
	for _, f := range byVulnerability {
		out.Counts.Total++
		if f.High {
			out.Counts.High++
		}
		if f.Severity == SeverityUnrated {
			out.Counts.Unrated++
		}
		out.Findings = append(out.Findings, f)
	}
	sort.Slice(out.Findings, func(i, j int) bool {
		if out.Findings[i].High != out.Findings[j].High {
			return out.Findings[i].High
		}
		if si, sj := score(out.Findings[i]), score(out.Findings[j]); si != sj {
			return si > sj
		}
		return out.Findings[i].ID < out.Findings[j].ID
	})
	if len(out.Findings) > maxFindings {
		out.Findings = out.Findings[:maxFindings]
	}
	return nil
}

func moreSevere(candidate, prior Finding) bool {
	if candidate.High != prior.High {
		return candidate.High
	}
	return score(candidate) > score(prior)
}

func score(f Finding) float64 {
	if f.CVSS == nil {
		return -1
	}
	return *f.CVSS
}

type osvError struct {
	reason string
	err    error
}

func (e *osvError) Error() string { return e.reason + ": " + e.err.Error() }

func reasonFor(err error) string {
	var oe *osvError
	if errors.As(err, &oe) {
		return oe.reason
	}
	return ReasonOSVUnavailable
}

// queryAll runs the batch queries, following every page, and returns each
// advisory ID with the query it matched. A query whose pages do not end is an
// incomplete answer, never a partial verdict.
func (a *Assessor) queryAll(ctx context.Context, queries []query) (map[string]query, error) {
	hits := map[string]query{}
	for start := 0; start < len(queries); start += osvBatchSize {
		batch := queries[start:min(start+osvBatchSize, len(queries))]
		tokens := make([]string, len(batch))
		pending := make([]int, len(batch))
		for i := range batch {
			pending[i] = i
		}
		for page := 0; len(pending) > 0; page++ {
			if page >= maxPagesPerQuery {
				return nil, &osvError{reason: ReasonOSVIncomplete, err: errors.New("advisory pages do not end")}
			}
			body := struct {
				Queries []osvQuery `json:"queries"`
			}{}
			for _, i := range pending {
				body.Queries = append(body.Queries, osvQuery{Package: osvPackage{Ecosystem: batch[i].ecosystem, Name: batch[i].name}, Version: batch[i].version, PageToken: tokens[i]})
			}
			var answer struct {
				Results []struct {
					Vulns []struct {
						ID string `json:"id"`
					} `json:"vulns"`
					NextPageToken string `json:"next_page_token"`
				} `json:"results"`
			}
			if err := a.call(ctx, http.MethodPost, "/v1/querybatch", body, &answer); err != nil {
				return nil, err
			}
			if len(answer.Results) != len(pending) {
				return nil, &osvError{reason: ReasonOSVIncomplete, err: errors.New("advisory answer does not match the questions")}
			}
			var next []int
			for k, result := range answer.Results {
				i := pending[k]
				for _, v := range result.Vulns {
					if v.ID != "" {
						if _, known := hits[v.ID]; !known {
							hits[v.ID] = batch[i]
						}
					}
				}
				if result.NextPageToken != "" {
					tokens[i] = result.NextPageToken
					next = append(next, i)
				}
			}
			pending = next
		}
	}
	return hits, nil
}

// fetchRecords returns the full record of every ID, from the shared cache
// where it is fresh.
func (a *Assessor) fetchRecords(ctx context.Context, ids []string) (map[string]osvRecord, error) {
	out := map[string]osvRecord{}
	var missing []string
	a.mu.Lock()
	for _, id := range ids {
		if cached, ok := a.cache[id]; ok && a.now().Sub(cached.at) < recordCacheTTL && !cached.missing {
			out[id] = cached.record
		} else {
			missing = append(missing, id)
		}
	}
	a.mu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}
	fetched, err := a.fetchConcurrently(ctx, missing)
	if err != nil {
		return nil, err
	}
	for id, record := range fetched {
		out[id] = record
	}
	if len(out) != len(ids) {
		return nil, &osvError{reason: ReasonOSVIncomplete, err: ctx.Err()}
	}
	return out, nil
}

type fetchedRecord struct {
	id     string
	record osvRecord
	err    error
}

// fetchConcurrently fetches records with a few workers; the first error wins.
func (a *Assessor) fetchConcurrently(ctx context.Context, ids []string) (map[string]osvRecord, error) {
	work := make(chan string)
	results := make(chan fetchedRecord)
	var wg sync.WaitGroup
	for range min(recordFetchWorkers, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range work {
				record, _, err := a.record(ctx, id)
				results <- fetchedRecord{id: id, record: record, err: err}
			}
		}()
	}
	go func() {
		defer close(work)
		for _, id := range ids {
			select {
			case work <- id:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	out := map[string]osvRecord{}
	var firstErr error
	for r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		out[r.id] = r.record
	}
	return out, firstErr
}

// record fetches one record; found is false for an ID OSV does not hold.
func (a *Assessor) record(ctx context.Context, id string) (osvRecord, bool, error) {
	a.mu.Lock()
	if cached, ok := a.cache[id]; ok && a.now().Sub(cached.at) < recordCacheTTL {
		a.mu.Unlock()
		return cached.record, !cached.missing, nil
	}
	a.mu.Unlock()
	var record osvRecord
	err := a.call(ctx, http.MethodGet, "/v1/vulns/"+url.PathEscape(id), nil, &record)
	var oe *osvError
	missing := errors.As(err, &oe) && oe.reason == "not_found"
	if err != nil && !missing {
		return record, false, err
	}
	a.mu.Lock()
	if len(a.cache) >= maxCachedRecords {
		for key, cached := range a.cache {
			if a.now().Sub(cached.at) >= recordCacheTTL || len(a.cache) >= maxCachedRecords {
				delete(a.cache, key)
			}
		}
	}
	a.cache[id] = cachedRecord{record: record, missing: missing, at: a.now()}
	a.mu.Unlock()
	return record, !missing, nil
}

// severityOf scores a record: its own CVSS v3/v2 vector, then the vector of
// the CVE record it names, then a CVSS-banded database label; otherwise it is
// unrated. A failed lookup is an error, never a lower severity.
func (a *Assessor) severityOf(ctx context.Context, record osvRecord) (*float64, string, error) {
	if s, ok := vectorScore(record); ok {
		return &s, severityFromCVSS(s), nil
	}
	for _, alias := range append(append([]string{}, record.Upstream...), record.Aliases...) {
		if !strings.HasPrefix(alias, "CVE-") || alias == record.ID {
			continue
		}
		upstream, found, err := a.record(ctx, alias)
		if err != nil {
			return nil, "", err
		}
		if !found {
			continue
		}
		if s, ok := vectorScore(upstream); ok {
			return &s, severityFromCVSS(s), nil
		}
		if label, ok := upstream.DatabaseSpecific.Severity.(string); ok && severityFromLabel(label) != SeverityUnrated {
			return nil, severityFromLabel(label), nil
		}
		break
	}
	if label, ok := record.DatabaseSpecific.Severity.(string); ok {
		return nil, severityFromLabel(label), nil
	}
	return nil, SeverityUnrated, nil
}

func vectorScore(record osvRecord) (float64, bool) {
	entries := append([]osvSeverity{}, record.Severity...)
	for _, affected := range record.Affected {
		entries = append(entries, affected.Severity...)
	}
	best, found := 0.0, false
	for _, kind := range []string{"CVSS_V3", "CVSS_V2"} {
		for _, entry := range entries {
			if entry.Type != kind {
				continue
			}
			if s, ok := scoreSeverity(entry.Type, entry.Score); ok && (!found || s > best) {
				best, found = s, true
			}
		}
		if found {
			return best, true
		}
	}
	return 0, false
}

func canonicalID(record osvRecord, id string) string {
	if strings.HasPrefix(id, "CVE-") {
		return id
	}
	for _, alias := range append(append([]string{}, record.Upstream...), record.Aliases...) {
		if strings.HasPrefix(alias, "CVE-") {
			return alias
		}
	}
	return id
}

// fixedVersion is the fixed version of the package in its ecosystem when the
// record names exactly one; never a commit.
func fixedVersion(record osvRecord, ecosystem, name string) string {
	fixed := map[string]bool{}
	for _, affected := range record.Affected {
		if affected.Package.Ecosystem != ecosystem || affected.Package.Name != name {
			continue
		}
		for _, r := range affected.Ranges {
			if r.Type != "ECOSYSTEM" {
				continue
			}
			for _, e := range r.Events {
				if e.Fixed != "" {
					fixed[e.Fixed] = true
				}
			}
		}
	}
	if len(fixed) != 1 {
		return ""
	}
	for version := range fixed {
		return version
	}
	return ""
}

func (a *Assessor) inBackoff() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.now().Before(a.backoffUntil)
}

func (a *Assessor) failed() {
	a.mu.Lock()
	a.backoffUntil = a.now().Add(osvBackoffDuration)
	a.mu.Unlock()
}

// call performs one OSV request. Only OSV's own failure starts the shared
// backoff: an error answer, or a transport failure while the caller's context
// is still live. A caller's cancellation or deadline never does.
func (a *Assessor) call(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	callCtx, cancel := context.WithTimeout(ctx, osvCallTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, method, a.baseURL+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := a.client.Do(request)
	if err != nil {
		if ctx.Err() == nil {
			a.failed()
		}
		return &osvError{reason: ReasonOSVUnavailable, err: err}
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotFound && method == http.MethodGet:
		return &osvError{reason: "not_found", err: errors.New("no such record")}
	case response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500:
		a.failed()
		return &osvError{reason: ReasonOSVUnavailable, err: fmt.Errorf("osv answered %d", response.StatusCode)}
	case response.StatusCode != http.StatusOK:
		return &osvError{reason: ReasonOSVUnavailable, err: fmt.Errorf("osv answered %d", response.StatusCode)}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, osvResponseLimit+1))
	if err != nil || len(raw) > osvResponseLimit {
		return &osvError{reason: ReasonOSVIncomplete, err: errors.New("osv answer is unreadable or too large")}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &osvError{reason: ReasonOSVIncomplete, err: err}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
