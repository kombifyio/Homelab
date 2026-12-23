package appcatalog

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/fulllocal"
)

const (
	indexDigestTTL        = 6 * time.Hour
	indexDigestFailureTTL = 10 * time.Minute
	indexDigestTotalTime  = 10 * time.Second
	indexDigestMaxCache   = 512
)

var (
	indexTagPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	indexDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// indexMediaTypes name a multi-platform image. A single-platform manifest is
// no answer: its digest does not start on every server.
var indexMediaTypes = map[string]bool{
	"application/vnd.oci.image.index.v1+json":                   true,
	"application/vnd.docker.distribution.manifest.list.v2+json": true,
}

// IndexDigests answers which multi-platform index digest a public registry
// publishes for one exact tag. A failed read is an empty answer, never a
// guess, and is remembered only briefly.
type IndexDigests struct {
	registry *UpdateChecker

	mu    sync.Mutex
	cache map[string]*indexDigestEntry
}

type indexDigestEntry struct {
	digest  string
	fetched time.Time
	// loading is closed when the running read ends; nil while none runs.
	loading chan struct{}
}

func (e *indexDigestEntry) fresh(now time.Time) bool {
	ttl := indexDigestTTL
	if e.digest == "" {
		ttl = indexDigestFailureTTL
	}
	return !e.fetched.IsZero() && now.Sub(e.fetched) <= ttl
}

// NewIndexDigests returns nil under Full Local, where no image name leaves the
// installation; a nil receiver knows no digest.
func NewIndexDigests() *IndexDigests {
	if fulllocal.Active() {
		return nil
	}
	return &IndexDigests{registry: NewUpdateChecker(), cache: map[string]*indexDigestEntry{}}
}

// Digest returns the index digest of tag in the repository of reference, or
// "" while it is unknown. With wait it reads the registry first when no fresh
// answer is cached; otherwise it starts that read in the background and
// answers from the cache.
func (d *IndexDigests) Digest(ctx context.Context, reference, tag string, wait bool) string {
	image := ParseImage(reference)
	if d == nil || !indexTagPattern.MatchString(tag) || !repoPattern.MatchString(image.Repo) {
		return ""
	}
	registry := image.Registry
	if registry == "lscr.io" {
		registry = "ghcr.io"
	}
	if _, ok := d.registry.endpoints(registry); !ok {
		return ""
	}
	key := registry + "/" + image.Repo + ":" + tag

	d.mu.Lock()
	entry := d.cache[key]
	if entry == nil {
		if len(d.cache) >= indexDigestMaxCache {
			for evicted := range d.cache {
				delete(d.cache, evicted)
				break
			}
		}
		entry = &indexDigestEntry{}
		d.cache[key] = entry
	}
	if !entry.fresh(d.registry.now()) && entry.loading == nil {
		entry.loading = make(chan struct{})
		go d.refresh(entry, registry, image.Repo, tag)
	}
	digest, loading := entry.digest, entry.loading
	d.mu.Unlock()

	if !wait || loading == nil {
		return digest
	}
	select {
	case <-loading:
	case <-ctx.Done():
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return entry.digest
}

func (d *IndexDigests) refresh(entry *indexDigestEntry, registry, repo, tag string) {
	ctx, cancel := context.WithTimeout(context.Background(), indexDigestTotalTime)
	defer cancel()
	digest := ""
	select {
	case d.registry.slots <- struct{}{}:
		if read, err := d.registry.fetchIndexDigest(ctx, registry, repo, tag); err == nil {
			digest = read
		}
		<-d.registry.slots
	case <-ctx.Done():
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// A tag can be republished, so an answer that could not be renewed is
	// dropped rather than served as current.
	entry.digest, entry.fetched = digest, d.registry.now()
	close(entry.loading)
	entry.loading = nil
}

// fetchIndexDigest reads the manifest headers of one tag.
func (c *UpdateChecker) fetchIndexDigest(ctx context.Context, registry, repo, tag string) (string, error) {
	endpoints, ok := c.endpoints(registry)
	if !ok {
		return "", fmt.Errorf("registry %q is not supported", registry)
	}
	bearer, err := c.pullToken(ctx, endpoints, repo)
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, fmt.Sprintf("%s/v2/%s/manifests/%s", endpoints.api, repo, tag), nil)
	if err != nil {
		return "", err
	}
	for mediaType := range indexMediaTypes {
		request.Header.Add("Accept", mediaType)
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := c.client.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	if response.StatusCode != http.StatusOK {
		return "", registryStatusError(response.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || !indexMediaTypes[mediaType] {
		return "", fmt.Errorf("registry tag %s is no multi-platform index", tag)
	}
	digest := response.Header.Get("Docker-Content-Digest")
	if !indexDigestPattern.MatchString(digest) {
		return "", fmt.Errorf("registry tag %s carries no sha256 digest", tag)
	}
	return digest, nil
}
