// Package cleanstart replaces the operating system of a machine from its
// running Linux (AP17.5, D-2026-12-30-10). The host stage checks the machine,
// asks the person to confirm the erase and starts a small system in memory with
// kexec. The memory stage writes the released golden image over the disk. Until
// the first write every failure ends in a normal restart of the old system: the
// host stage changes no boot entry.
package cleanstart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"

	"github.com/kombifyio/homelab/pkg/sigstoreverify"
)

const (
	manifestSchema = "homelab.clean-start/v1"
	ubuntuVersion  = "26.04"
	imageRepo      = "https://github.com/kombifyio/Homelab"
	imageWorkflow  = imageRepo + "/.github/workflows/golden-image.yml@refs/heads/main"

	maxManifestBytes = 4 << 20
	maxChunkBytes    = 64 << 20
	maxImageBytes    = 16 << 30
	maxVirtualBytes  = 1 << 40
)

// These are variables so that a lab build can serve an unpublished candidate; a release build never changes them.
var (
	releaseList      = "https://api.github.com/repos/kombifyio/stackKits/releases?per_page=30"
	releaseDownloads = "https://github.com/kombifyio/stackKits/releases/download/"
	verifyManifest   = verifyManifestSignature
)

var (
	releaseTag  = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	sha256Hex   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	releaseFile = regexp.MustCompile(`^kombify-golden-image-[A-Za-z0-9._-]+$`)
)

// File is one release asset with its verified size and digest.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest names everything a clean start downloads. Its signature is the only
// trust anchor: every later byte is checked against a digest it holds, the image
// one chunk at a time, so no unverified byte reaches a disk.
type Manifest struct {
	SchemaVersion string `json:"schemaVersion"`
	Release       string `json:"release"`
	Ubuntu        string `json:"ubuntu"`
	Architecture  string `json:"architecture"`
	Kernel        File   `json:"kernel"`
	Initrd        File   `json:"initrd"`
	Image         struct {
		Size        int64    `json:"size"`
		VirtualSize int64    `json:"virtualSize"`
		SHA256      string   `json:"sha256"`
		Parts       []File   `json:"parts"`
		ChunkSize   int64    `json:"chunkSize"`
		Chunks      []string `json:"chunks"`
	} `json:"image"`
}

func manifestName(release string) string {
	return "kombify-golden-image-" + release + "-ubuntu-" + ubuntuVersion + "-amd64.clean-start.json"
}

func signatureName(release string) string {
	return strings.TrimSuffix(manifestName(release), ".json") + ".sigstore.json"
}

func parseManifest(raw []byte, release string) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("the clean-start manifest is not valid JSON: %w", err)
	}
	if m.SchemaVersion != manifestSchema || m.Release != release || m.Ubuntu != ubuntuVersion || m.Architecture != "amd64" {
		return nil, errors.New("the clean-start manifest describes another release or system")
	}
	for _, file := range append([]File{m.Kernel, m.Initrd}, m.Image.Parts...) {
		if !releaseFile.MatchString(file.Name) || file.Size <= 0 || !sha256Hex.MatchString(file.SHA256) {
			return nil, errors.New("the clean-start manifest names an invalid file")
		}
	}
	if m.Kernel.Size > 256<<20 || m.Initrd.Size > 1<<30 {
		return nil, errors.New("the clean-start manifest names an oversized boot file")
	}
	img := &m.Image
	var parts int64
	for _, part := range img.Parts {
		parts += part.Size
	}
	if img.Size <= 0 || img.Size > maxImageBytes || parts != img.Size || !sha256Hex.MatchString(img.SHA256) ||
		img.VirtualSize <= 0 || img.VirtualSize > maxVirtualBytes || img.VirtualSize%512 != 0 ||
		img.ChunkSize < 1<<20 || img.ChunkSize > maxChunkBytes ||
		int64(len(img.Chunks)) != (img.Size+img.ChunkSize-1)/img.ChunkSize {
		return nil, errors.New("the clean-start manifest describes an inconsistent image")
	}
	for _, chunk := range img.Chunks {
		if !sha256Hex.MatchString(chunk) {
			return nil, errors.New("the clean-start manifest holds an invalid chunk digest")
		}
	}
	return &m, nil
}

// verifyManifestSignature accepts only a manifest that the golden image
// workflow signed on main of the source repository.
func verifyManifestSignature(raw, bundle []byte, name string) error {
	verifier, err := sigstoreverify.New(sigstoreverify.Options{
		GitHubPrivateInstance: true,
		PredicateType:         "https://slsa.dev/provenance/v1",
		SubjectName:           name,
		Identity: sigstoreverify.Identity{
			Issuer:    "https://token.actions.githubusercontent.com",
			SANRegexp: "^" + regexp.QuoteMeta(imageWorkflow) + "$",
			Extensions: certificate.Extensions{
				SourceRepositoryURI:             imageRepo,
				SourceRepositoryOwnerURI:        "https://github.com/kombifyio",
				SourceRepositoryRef:             "refs/heads/main",
				SourceRepositoryIdentifier:      "1129956899",
				SourceRepositoryOwnerIdentifier: "249091777",
				BuildSignerURI:                  imageWorkflow,
				BuildConfigURI:                  imageWorkflow,
				RunnerEnvironment:               "github-hosted",
			},
			BuildTriggers: []string{"workflow_dispatch"},
		},
	})
	if err != nil {
		return err
	}
	return verifier.Verify(raw, bundle)
}

var httpClient = &http.Client{
	Timeout: 10 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("refused a redirect away from HTTPS")
		}
		return nil
	},
}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "kombify-clean-start")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered HTTP %d", req.URL.Host, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("the answer of %s is larger than expected", req.URL.Host)
	}
	return raw, nil
}

// newestRelease finds the newest stable release that carries a clean-start
// image. Not every kit release has one.
func newestRelease(ctx context.Context) (string, error) {
	raw, err := get(ctx, releaseList, 32<<20)
	if err != nil {
		return "", fmt.Errorf("list the published releases: %w", err)
	}
	var releases []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &releases); err != nil {
		return "", fmt.Errorf("list the published releases: %w", err)
	}
	for _, release := range releases {
		if release.Draft || release.Prerelease || !releaseTag.MatchString(release.Tag) {
			continue
		}
		// The signature goes up last, so its presence marks a complete set.
		for _, asset := range release.Assets {
			if asset.Name == signatureName(release.Tag) {
				return release.Tag, nil
			}
		}
	}
	return "", errors.New("no published release carries an image for a clean start yet")
}

// loadManifest downloads and authenticates the manifest of one release, or of
// the newest one that has an image.
func loadManifest(ctx context.Context, release string) (*Manifest, []byte, error) {
	if release == "" {
		var err error
		if release, err = newestRelease(ctx); err != nil {
			return nil, nil, err
		}
	}
	if !releaseTag.MatchString(release) {
		return nil, nil, errors.New("the release must be an exact tag such as v0.80.0")
	}
	name := manifestName(release)
	raw, err := get(ctx, releaseDownloads+release+"/"+name, maxManifestBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("download the image manifest of %s: %w", release, err)
	}
	bundle, err := get(ctx, releaseDownloads+release+"/"+signatureName(release), maxManifestBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("download the image signature of %s: %w", release, err)
	}
	if err := verifyManifest(raw, bundle, name); err != nil {
		return nil, nil, fmt.Errorf("the image manifest of %s is not signed by the kombify image build: %w", release, err)
	}
	manifest, err := parseManifest(raw, release)
	return manifest, raw, err
}
