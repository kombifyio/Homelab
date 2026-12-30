package appreleases

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/kombifyio/homelab/pkg/sigstoreverify"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
)

const (
	pointerSchemaVersion            = "stackkit.application-releases-pointer/v1"
	qualificationIndexSchemaVersion = "stackkit.app-update-qualification-index/v1"
	feedAttestationSubject          = "feed.json"
	qualIndexAttestationSubject     = "qualification-index-v1.json"
)

// generationPointerArtifact matches scripts/release/publish-application-releases-r2.mjs.
type generationPointerArtifact struct {
	URL          string `json:"url"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size,omitempty"`
	BundleURL    string `json:"bundleUrl"`
	BundleSHA256 string `json:"bundleSha256"`
}

// generationPointer matches stackkit.application-releases-pointer/v1 published at latest-pointer-v1.json.
type generationPointer struct {
	SchemaVersion      string                    `json:"schemaVersion"`
	Sequence           int64                     `json:"sequence"`
	GeneratedAt        time.Time                 `json:"generatedAt"`
	Feed               generationPointerArtifact `json:"feed"`
	QualificationIndex generationPointerArtifact `json:"qualificationIndex"`
}

type QualificationIndex struct {
	verifiedDigest string
	SchemaVersion  string               `json:"schemaVersion"`
	Sequence       int64                `json:"sequence"`
	GeneratedAt    time.Time            `json:"generatedAt"`
	V1FeedSHA256   string               `json:"v1FeedSha256"`
	Entries        []QualificationEntry `json:"entries"`
}

type QualificationEntry struct {
	ReceiptURL                string    `json:"receipt_url"`
	ReceiptSHA256             string    `json:"receipt_sha256"`
	BundleSHA256              string    `json:"bundle_sha256"`
	Mode                      string    `json:"mode"`
	Module                    string    `json:"module"`
	Kit                       string    `json:"kit"`
	OSPin                     string    `json:"os_pin"`
	GuardVersion              string    `json:"guard_version"`
	PlatformArch              string    `json:"platform_arch"`
	TargetIndexDigest         string    `json:"target_index_digest"`
	OldPlatformManifestDigest string    `json:"old_platform_manifest_digest"`
	NewPlatformManifestDigest string    `json:"new_platform_manifest_digest"`
	ExpiresAt                 time.Time `json:"expires_at"`
}

func digest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// errUnreachable: the asset host did not answer. It says nothing about the
// generation this reader already verified.
var errUnreachable = errors.New("asset host unreachable")

// current returns the verified generation when the pointer still names it.
func (r *Reader) current(pointer string) (*Feed, map[string]int, *QualificationIndex, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.feed, r.index, r.qualification, r.verified && r.pointer == pointer
}

func (r *Reader) readSignedGeneration(ctx context.Context) (*Feed, map[string]int, *QualificationIndex, error) {
	if r.watermarks == nil {
		return nil, nil, nil, errors.New("watermark store unavailable")
	}
	pointerBytes, err := r.fetchAsset(ctx, r.feedURL, maxReceiptBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	pointerDigest := digest(pointerBytes)
	if feed, index, qualification, ok := r.current(pointerDigest); ok {
		return feed, index, qualification, nil
	}
	var pointer generationPointer
	if json.Unmarshal(pointerBytes, &pointer) != nil || pointer.SchemaVersion != pointerSchemaVersion || pointer.Sequence <= 0 {
		return nil, nil, nil, errors.New("invalid generation pointer")
	}
	feedBytes, err := r.fetchAsset(ctx, pointer.Feed.URL, maxFeedBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	feedBundle, err := r.fetchAsset(ctx, pointer.Feed.BundleURL, maxFeedBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	indexBytes, err := r.fetchAsset(ctx, pointer.QualificationIndex.URL, maxFeedBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	indexBundle, err := r.fetchAsset(ctx, pointer.QualificationIndex.BundleURL, maxFeedBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	feedDigest := digest(feedBytes)
	indexDigest := digest(indexBytes)
	if feedDigest != pointer.Feed.SHA256 ||
		digest(feedBundle) != pointer.Feed.BundleSHA256 ||
		indexDigest != pointer.QualificationIndex.SHA256 ||
		digest(indexBundle) != pointer.QualificationIndex.BundleSHA256 {
		return nil, nil, nil, errors.New("generation digest mismatch")
	}
	verifySignature := r.verifySignature
	if verifySignature == nil {
		verifySignature = verifyPublishedSignature
	}
	if err = verifySignature(feedBytes, feedBundle, feedAttestationSubject); err != nil {
		return nil, nil, nil, err
	}
	if err = verifySignature(indexBytes, indexBundle, qualIndexAttestationSubject); err != nil {
		return nil, nil, nil, err
	}
	var qualification QualificationIndex
	if json.Unmarshal(indexBytes, &qualification) != nil ||
		qualification.SchemaVersion != qualificationIndexSchemaVersion ||
		qualification.Sequence != pointer.Sequence ||
		qualification.V1FeedSHA256 != feedDigest {
		return nil, nil, nil, errors.New("invalid qualification index")
	}
	feed, index, err := decodeFeed(feedBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	now := r.now()
	for _, instant := range []time.Time{pointer.GeneratedAt, qualification.GeneratedAt, feed.GeneratedAt} {
		if instant.IsZero() || instant.After(now.Add(5*time.Minute)) || now.Sub(instant) > MaxFeedAge {
			return nil, nil, nil, errors.New("generation outside freshness window")
		}
	}
	if err = r.watermarks.CommitWatermark(ctx, FeedWatermark{
		FeedKey:     PointerURL,
		Sequence:    qualification.Sequence,
		IndexSHA256: indexDigest,
		GeneratedAt: qualification.GeneratedAt,
	}); err != nil {
		return nil, nil, nil, err
	}
	qualification.verifiedDigest = indexDigest
	r.mu.Lock()
	r.pointer = pointerDigest
	r.mu.Unlock()
	return feed, index, &qualification, nil
}

func verifyPublishedSignature(raw, bundle []byte, subjectName string) error {
	repository := "https://github.com/kombifyio/Homelab"
	workflow := repository + "/.github/workflows/application-releases-feed.yml@refs/heads/main"
	verifier, err := sigstoreverify.New(sigstoreverify.Options{
		GitHubPrivateInstance: true,
		PredicateType:         "https://slsa.dev/provenance/v1",
		SubjectName:           subjectName,
		Identity: sigstoreverify.Identity{
			Issuer:    "https://token.actions.githubusercontent.com",
			SANRegexp: `^https://github\.com/kombifyio/Homelab/\.github/workflows/application-releases-feed\.yml@refs/heads/main$`,
			Extensions: certificate.Extensions{
				SourceRepositoryURI:                 repository,
				SourceRepositoryOwnerURI:            "https://github.com/kombifyio",
				SourceRepositoryRef:                 "refs/heads/main",
				SourceRepositoryIdentifier:          "1129956899",
				SourceRepositoryOwnerIdentifier:     "249091777",
				SourceRepositoryVisibilityAtSigning: "internal",
				BuildSignerURI:                      workflow,
				BuildConfigURI:                      workflow,
				RunnerEnvironment:                   "github-hosted",
			},
		},
	})
	if err != nil {
		return err
	}
	return verifier.Verify(raw, bundle)
}

func (r *Reader) fetchAsset(ctx context.Context, address string, limit int64) ([]byte, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "assets.kombify.io" || parsed.User != nil {
		return nil, errors.New("invalid asset URL")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := r.client.Do(request)
	if err != nil {
		return nil, errors.Join(errUnreachable, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= http.StatusInternalServerError || response.StatusCode == http.StatusTooManyRequests {
		return nil, errUnreachable
	}
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("asset fetch failed")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, errors.Join(errUnreachable, err)
	}
	if int64(len(body)) > limit {
		return nil, errors.New("asset exceeds size limit")
	}
	return body, nil
}
