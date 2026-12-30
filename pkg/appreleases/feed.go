// Package appreleases reads the StackKits application release feed
// (`stackkit.application-releases/v1`, StackKits schemas/
// stackkit-application-releases-v1.schema.json): per StackKits-managed
// application the newer upstream versions of its entry image within the
// track, whether the catalog admitted (tested) each one, and the known
// advisories of the upstream project.
//
// The feed is an observation, not a release. Homelab admits it only with a
// signed, fresh qualification index and a durable replay watermark.
package appreleases

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/fulllocal"
)

const (
	PointerURL = "https://assets.kombify.io/stackkits/applications/latest-pointer-v1.json"

	// SchemaVersion is the only feed version this reader admits.
	SchemaVersion = "stackkit.application-releases/v1"

	// MaxFeedAge is how old a feed may be and still count as verified.
	MaxFeedAge = 48 * time.Hour

	// Each refresh reads the pointer of about one kilobyte. The generation
	// itself is read only when the pointer names a new one.
	refreshInterval = 2 * time.Minute
	failureInterval = 5 * time.Minute
	requestTimeout  = 10 * time.Second
	maxFeedBytes    = 8 << 20
	maxReceiptBytes = 64 << 10
)

// Reason codes of a feed that cannot be used.
const (
	ReasonFeedPending     = "feed_pending"
	ReasonFeedUnreachable = "feed_unreachable"
	ReasonFeedInvalid     = "feed_invalid"
	ReasonReceiptMismatch = "receipt_mismatch"
	ReasonFeedStale       = "feed_stale"
	ReasonFeedDisabled    = "feed_disabled"
)

// Feed is the decoded feed. Unknown fields are tolerated: the producer may
// add per-candidate release notes or publish dates.
type Feed struct {
	SchemaVersion string        `json:"schemaVersion"`
	GeneratedAt   time.Time     `json:"generatedAt"`
	Applications  []Application `json:"applications"`
	Databases     []Database    `json:"databases,omitempty"`
}

// Application is one watched application entry image.
type Application struct {
	Module        string      `json:"module"`
	CatalogModule string      `json:"catalogModule,omitempty"`
	Service       string      `json:"service"`
	Image         string      `json:"image"`
	Track         string      `json:"track"`
	Current       Current     `json:"current"`
	Status        string      `json:"status"`
	ObservedAt    time.Time   `json:"observedAt"`
	Evidence      []Evidence  `json:"evidence"`
	Candidates    []Candidate `json:"candidates"`
	NextMajor     *NextMajor  `json:"nextMajor,omitempty"`
	Advisories    []Advisory  `json:"advisories"`
}

// Current is the catalog pin the feed observed from.
type Current struct {
	Version string `json:"version"`
	Ref     string `json:"ref"`
	Digest  string `json:"digest,omitempty"`
}

// Evidence is one source observation of an application.
type Evidence struct {
	Kind       string    `json:"kind"`
	Source     string    `json:"source"`
	Status     string    `json:"status"`
	ObservedAt time.Time `json:"observedAt"`
}

// Candidate is one newer in-track version of the entry image.
type Candidate struct {
	Version         string            `json:"version"`
	Ref             string            `json:"ref"`
	Digest          string            `json:"digest"`
	Platforms       map[string]string `json:"platforms"`
	Tested          bool              `json:"tested"`
	ReleaseNotesURL string            `json:"releaseNotesUrl,omitempty"`
	PublishedAt     string            `json:"publishedAt,omitempty"`
	// FirstObservedAt is when the feed first carried a version whose
	// publication date nobody records.
	FirstObservedAt string `json:"firstObservedAt,omitempty"`
	// PreRelease is upstream's own mark on its GitHub release.
	PreRelease bool `json:"preRelease,omitempty"`
}

// NextMajor is the newest stable release above the watched major.
type NextMajor struct {
	Version         string `json:"version"`
	PublishedAt     string `json:"publishedAt"`
	ReleaseNotesURL string `json:"releaseNotesUrl"`
}

// Advisory is one upstream security advisory.
type Advisory struct {
	ID             string   `json:"id"`
	Aliases        []string `json:"aliases,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	Severity       string   `json:"severity"`
	CVSS           *CVSS    `json:"cvss,omitempty"`
	AffectedRange  string   `json:"affectedRange,omitempty"`
	FixedVersion   string   `json:"fixedVersion,omitempty"`
	AffectsCurrent *bool    `json:"affectsCurrent"`
	URL            string   `json:"url"`
	PublishedAt    string   `json:"publishedAt,omitempty"`
}

// CVSS is the advisory score when the source states one.
type CVSS struct {
	Score  *float64 `json:"score,omitempty"`
	Vector string   `json:"vector,omitempty"`
}

// Status is what the reader holds now. A Status that is not Verified carries
// no applications.
type Status struct {
	Verified      bool
	Reason        string
	GeneratedAt   time.Time
	FetchedAt     time.Time
	feed          *Feed
	index         map[string]int
	qualification *QualificationIndex
}

// Reader keeps the feed fresh in the background. It never blocks a caller on
// the network: the first read starts a fetch and reports feed_pending.
type Reader struct {
	client          *http.Client
	now             func() time.Time
	feedURL         string
	watermarks      FeedWatermarkStore
	verifySignature func(raw, bundle []byte, subjectName string) error

	mu            sync.Mutex
	pointer       string // digest of the pointer that named the verified generation
	loading       bool
	next          time.Time
	fetched       time.Time
	feed          *Feed
	index         map[string]int
	qualification *QualificationIndex
	failure       string
	verified      bool
}

// NewReader returns the reader of the published feed. In Full Local it
// returns nil: the edition sends nothing to the public asset host, so every
// fact reports feed_disabled.
func NewReader(stores ...FeedWatermarkStore) *Reader {
	if fulllocal.Active() {
		return nil
	}
	reader := &Reader{
		client: &http.Client{Timeout: requestTimeout, CheckRedirect: sameHostRedirect}, now: func() time.Time { return time.Now().UTC() },
		feedURL: PointerURL, failure: ReasonFeedPending,
	}
	if len(stores) > 0 {
		reader.watermarks = stores[0]
	}
	return reader
}

// Status returns the current feed state and starts a refresh when one is due.
func (r *Reader) Status() Status {
	if r == nil {
		return Status{Reason: ReasonFeedDisabled}
	}
	now := r.now()
	r.mu.Lock()
	if !r.loading && !now.Before(r.next) {
		r.loading = true
		go r.refresh()
	}
	status := r.snapshotLocked(now)
	r.mu.Unlock()
	return status
}

// Snapshot returns the current verified state without starting a refresh.
// It is safe to use during a database transaction: it never performs network
// or database I/O. A missing, failed or stale feed remains unverified.
func (r *Reader) Snapshot() Status {
	if r == nil {
		return Status{Reason: ReasonFeedDisabled}
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(now)
}

func (r *Reader) snapshotLocked(now time.Time) Status {
	status := Status{Reason: r.failure, FetchedAt: r.fetched}
	if r.verified && r.feed != nil {
		status.GeneratedAt = r.feed.GeneratedAt
		if now.Sub(r.feed.GeneratedAt) > MaxFeedAge || r.qualification == nil || now.Sub(r.qualification.GeneratedAt) > MaxFeedAge {
			status.Reason = ReasonFeedStale
		} else {
			status.Verified, status.Reason, status.feed, status.index, status.qualification = true, "", r.feed, r.index, r.qualification
		}
	}
	return status
}

// sameHostRedirect follows a redirect only to the asset host itself.
func sameHostRedirect(request *http.Request, via []*http.Request) error {
	if len(via) >= 3 || len(via) == 0 || request.URL.Scheme != "https" || request.URL.Host != via[0].URL.Host {
		return http.ErrUseLastResponse
	}
	return nil
}

func (r *Reader) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*requestTimeout)
	defer cancel()
	feed, index, qualification, err := r.readSignedGeneration(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.loading = false
	r.fetched = r.now()
	if errors.Is(err, errUnreachable) {
		// Nothing new was learned. A verified generation stays in force until
		// it is MaxFeedAge old.
		if !r.verified {
			r.failure = ReasonFeedUnreachable
		}
		r.next = r.fetched.Add(refreshInterval)
		return
	}
	if err != nil {
		r.failure, r.verified, r.feed, r.index, r.qualification = ReasonFeedInvalid, false, nil, nil, nil
		r.next = r.fetched.Add(failureInterval)
		return
	}
	r.failure, r.verified, r.feed, r.index, r.qualification = "", true, feed, index, qualification
	r.next = r.fetched.Add(refreshInterval)
}

func decodeFeed(body []byte) (*Feed, map[string]int, error) {
	var feed Feed
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&feed); err != nil {
		return nil, nil, err
	}
	if feed.SchemaVersion != SchemaVersion || feed.GeneratedAt.IsZero() || len(feed.Applications) == 0 {
		return nil, nil, fmt.Errorf("appreleases: not a %s feed", SchemaVersion)
	}
	index := make(map[string]int, len(feed.Applications))
	for i, application := range feed.Applications {
		if key := imageKey(application.Image); key != "" {
			if _, taken := index[key]; taken {
				// Repository-only readers cannot distinguish these owners.
				index[key] = ambiguousApplication
			} else {
				index[key] = i
			}
		}
	}
	return &feed, index, nil
}

// imageKey is the registry and repository of an image reference; tag and
// digest do not take part.
func imageKey(reference string) string {
	image := appcatalog.ParseImage(reference)
	if image.Repo == "" {
		return ""
	}
	return image.Registry + "/" + image.Repo
}

const ambiguousApplication = -1

// ForRuntime confines a verified snapshot to the image and runtime from
// the installation's measured inspection. A later selection on the same
// snapshot cannot switch to another application sharing the repository.
func (s Status) ForRuntime(image, module string) (Status, bool) {
	key := imageKey(image)
	position, ok := s.index[key]
	if !s.Verified || s.feed == nil || !ok || len(module) > 128 || !qualificationModuleID.MatchString(module) {
		return Status{}, false
	}
	if position == ambiguousApplication {
		for i := range s.feed.Applications {
			app := &s.feed.Applications[i]
			if app.CatalogModule != module || imageKey(app.Image) != key {
				continue
			}
			if position != ambiguousApplication {
				return Status{}, false
			}
			position = i
		}
	}
	if position < 0 || position >= len(s.feed.Applications) || s.feed.Applications[position].CatalogModule != module {
		return Status{}, false
	}
	s.index = map[string]int{key: position}
	return s, true
}

// Application returns only an unambiguous owner of the image's repository.
func (s Status) Application(image string) (*Application, bool) {
	if !s.Verified || s.feed == nil {
		return nil, false
	}
	position, ok := s.index[imageKey(image)]
	if !ok || position < 0 || position >= len(s.feed.Applications) {
		return nil, false
	}
	return &s.feed.Applications[position], true
}
