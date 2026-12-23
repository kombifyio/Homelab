package appreleases

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type testWatermark struct {
	value FeedWatermark
	fail  bool
}

func (store *testWatermark) CommitWatermark(_ context.Context, next FeedWatermark) error {
	if store.fail || next.Sequence < store.value.Sequence || (next.Sequence == store.value.Sequence && (next.IndexSHA256 != store.value.IndexSHA256 || !next.GeneratedAt.Equal(store.value.GeneratedAt))) {
		return ErrWatermarkRejected
	}
	store.value = next
	return nil
}

type testTransport map[string][]byte

func (transport testTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	body, ok := transport[request.URL.Path]
	if !ok {
		return nil, errors.New("missing asset")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header)}, nil
}

func signedFixture(t *testing.T, now time.Time, sequence int64, store FeedWatermarkStore) (*Reader, testTransport) {
	t.Helper()
	feed := Feed{SchemaVersion: SchemaVersion, GeneratedAt: now, Applications: []Application{{Image: "example/app"}}}
	feedBytes, _ := json.Marshal(feed)
	index := QualificationIndex{
		SchemaVersion: qualificationIndexSchemaVersion,
		Sequence:      sequence,
		GeneratedAt:   now,
		V1FeedSHA256:  digest(feedBytes),
		Entries:       []QualificationEntry{},
	}
	indexBytes, _ := json.Marshal(index)
	feedBundle := []byte("valid:" + feedAttestationSubject)
	indexBundle := []byte("valid:" + qualIndexAttestationSubject)
	base := "https://assets.kombify.io"
	pointer := generationPointer{
		SchemaVersion: pointerSchemaVersion,
		Sequence:      sequence,
		GeneratedAt:   now,
		Feed: generationPointerArtifact{
			URL:          base + "/generations/feed.json",
			SHA256:       digest(feedBytes),
			BundleURL:    base + "/generations/feed.intoto.jsonl",
			BundleSHA256: digest(feedBundle),
		},
		QualificationIndex: generationPointerArtifact{
			URL:          base + "/generations/qualification-index-v1.json",
			SHA256:       digest(indexBytes),
			BundleURL:    base + "/generations/qualification-index-v1.intoto.jsonl",
			BundleSHA256: digest(indexBundle),
		},
	}
	pointerBytes, _ := json.Marshal(pointer)
	transport := testTransport{
		"/pointer":                                         pointerBytes,
		"/generations/feed.json":                           feedBytes,
		"/generations/feed.intoto.jsonl":                   feedBundle,
		"/generations/qualification-index-v1.json":         indexBytes,
		"/generations/qualification-index-v1.intoto.jsonl": indexBundle,
	}
	reader := &Reader{
		client:     &http.Client{Transport: transport},
		feedURL:    base + "/pointer",
		now:        func() time.Time { return now },
		watermarks: store,
		verifySignature: func(_ []byte, bundle []byte, subjectName string) error {
			if string(bundle) != "valid:"+subjectName {
				return errors.New("bad signature or subject")
			}
			return nil
		},
	}
	return reader, transport
}

func TestGenerationReplayAndStoreFailure(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	store := &testWatermark{}
	reader, _ := signedFixture(t, now, 2, store)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err != nil {
		t.Fatal(err)
	}
	reader, _ = signedFixture(t, now, 2, store)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err != nil {
		t.Fatal(err)
	}
	reader, _ = signedFixture(t, now, 1, store)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
		t.Fatal("older sequence accepted")
	}
	reader, _ = signedFixture(t, now.Add(time.Second), 2, store)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
		t.Fatal("changed generation accepted")
	}
	store.fail = true
	reader, _ = signedFixture(t, now, 3, store)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
		t.Fatal("unreadable store accepted")
	}
}

func TestGenerationRejectsForgedSwappedAndStale(t *testing.T) {
	now := time.Now().UTC()
	for _, asset := range []string{"/generations/feed.intoto.jsonl", "/generations/qualification-index-v1.intoto.jsonl"} {
		reader, transport := signedFixture(t, now, 1, &testWatermark{})
		transport[asset] = []byte("forged")
		if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
			t.Fatalf("forged %s accepted", asset)
		}
	}
	// Swapping feed and qualification-index bundles (even with matching pointer digests) must fail subject check.
	reader, transport := signedFixture(t, now, 1, &testWatermark{})
	transport["/generations/feed.intoto.jsonl"] = []byte("valid:" + qualIndexAttestationSubject)
	var swappedPtr generationPointer
	_ = json.Unmarshal(transport["/pointer"], &swappedPtr)
	swappedPtr.Feed.BundleSHA256 = digest(transport["/generations/feed.intoto.jsonl"])
	transport["/pointer"], _ = json.Marshal(swappedPtr)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
		t.Fatal("subject-swapped attestation bundle accepted")
	}

	for _, offset := range []time.Duration{-MaxFeedAge - time.Second, 5*time.Minute + time.Second} {
		reader, _ := signedFixture(t, now.Add(offset), 1, &testWatermark{})
		reader.now = func() time.Time { return now }
		if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
			t.Fatalf("timestamp %v accepted", offset)
		}
	}
	reader, transport = signedFixture(t, now, 1, &testWatermark{})
	transport["/generations/feed.json"] = []byte("changed")
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
		t.Fatal("feed mismatch accepted")
	}
	reader, transport = signedFixture(t, now, 1, &testWatermark{})
	var index QualificationIndex
	if err := json.Unmarshal(transport["/generations/qualification-index-v1.json"], &index); err != nil {
		t.Fatal(err)
	}
	index.V1FeedSHA256 = "sha256:" + strings.Repeat("d", 64)
	transport["/generations/qualification-index-v1.json"], _ = json.Marshal(index)
	var pointer generationPointer
	if err := json.Unmarshal(transport["/pointer"], &pointer); err != nil {
		t.Fatal(err)
	}
	pointer.QualificationIndex.SHA256 = digest(transport["/generations/qualification-index-v1.json"])
	transport["/pointer"], _ = json.Marshal(pointer)
	if _, _, _, err := reader.readSignedGeneration(context.Background()); err == nil {
		t.Fatal("qualification index feed hash mismatch accepted")
	}
}

func TestFullLocalDisabledReaderZeroEgress(t *testing.T) {
	var disabled *Reader
	status := disabled.Status()
	if status.Verified || status.Reason != ReasonFeedDisabled {
		t.Fatalf("expected unverified ReasonFeedDisabled, got %+v", status)
	}
}

func TestQualificationIsNodeSpecificAndModeScoped(t *testing.T) {
	old := "sha256:" + strings.Repeat("a", 64)
	newAMD64 := "sha256:" + strings.Repeat("b", 64)
	newARM64 := "sha256:" + strings.Repeat("e", 64)
	indexDigest := "sha256:" + strings.Repeat("c", 64)
	application := Application{
		Module:  "vaultwarden",
		Image:   "ghcr.io/dani-garcia/vaultwarden",
		Status:  EvidenceVerified,
		Current: Current{Version: "1.37.2"},
		Candidates: []Candidate{{
			Version: "1.37.5",
			Digest:  indexDigest,
			Tested:  false, // conservative V1 bit stays false when only amd64 is qualified
			Platforms: map[string]string{
				"linux/amd64": newAMD64,
				"linux/arm64": newARM64,
			},
		}},
	}
	status := Status{
		Verified: true,
		feed:     &Feed{Applications: []Application{application}},
		index:    map[string]int{imageKey(application.Image): 0},
		qualification: &QualificationIndex{
			Entries: []QualificationEntry{{
				Mode:                      "standard",
				Module:                    "vaultwarden",
				Kit:                       "basement-kit",
				OSPin:                     "ubuntu-26.04",
				PlatformArch:              "linux/amd64",
				TargetIndexDigest:         indexDigest,
				OldPlatformManifestDigest: old,
				NewPlatformManifestDigest: newAMD64,
				ExpiresAt:                 time.Now().Add(time.Hour),
			}},
		},
	}

	// Phase 1a Ask me (Mode == "") on amd64 node qualifies from standard receipt even when V1 tested==false.
	askAMD64 := QualificationContext{Arch: "amd64", Kit: "basement-kit", OSPin: "ubuntu-26.04"}
	if got := status.EvaluateWithQualification("ghcr.io/dani-garcia/vaultwarden@"+old, "1.37.2", askAMD64); got.LatestTested == nil {
		t.Fatal("amd64 Ask me not qualified from standard receipt")
	}

	// Same feed on arm64 node remains unqualified.
	askARM64 := QualificationContext{Arch: "arm64", Kit: "basement-kit", OSPin: "ubuntu-26.04"}
	if got := status.EvaluateWithQualification("ghcr.io/dani-garcia/vaultwarden@"+old, "1.37.2", askARM64); got.LatestTested != nil {
		t.Fatal("arm64 incorrectly qualified on amd64-only receipt")
	}

	// advanced_guard mode MUST NOT accept a standard receipt.
	autoAMD64 := QualificationContext{Arch: "amd64", Kit: "basement-kit", OSPin: "ubuntu-26.04", Mode: "advanced_guard", GuardVersion: "0.46.0"}
	if got := status.EvaluateWithQualification("ghcr.io/dani-garcia/vaultwarden@"+old, "1.37.2", autoAMD64); got.LatestTested != nil {
		t.Fatal("advanced_guard incorrectly accepted standard receipt")
	}

	now := time.Now().UTC()
	status.feed.GeneratedAt = now
	index := status.qualification
	index.Sequence, index.GeneratedAt, index.verifiedDigest = 7, now, digest([]byte("index"))
	image := "ghcr.io/dani-garcia/vaultwarden@" + old
	if _, ok := status.AutomaticUpdate(image, "1.37.2", autoAMD64, now); ok {
		t.Fatal("a standard receipt cannot authorize an automatic update")
	}
	receipt := &index.Entries[0]
	receipt.Mode, receipt.GuardVersion, receipt.ReceiptSHA256 = "advanced_guard", autoAMD64.GuardVersion, digest([]byte("receipt"))
	got, ok := status.AutomaticUpdate(image, "1.37.2", autoAMD64, now)
	if !ok || !got.Offer.Tested || got.Offer.Digest != indexDigest || got.Receipt != *receipt ||
		got.Watermark.IndexSHA256 != index.verifiedDigest || got.Watermark.Sequence != 7 || !got.ValidUntil.Equal(receipt.ExpiresAt) {
		t.Fatal("the selected offer must carry the exact node receipt, generation and expiry")
	}
	for _, field := range []*string{&receipt.Module, &receipt.GuardVersion, &receipt.Kit, &receipt.OSPin, &receipt.PlatformArch,
		&receipt.OldPlatformManifestDigest, &receipt.NewPlatformManifestDigest, &receipt.TargetIndexDigest, &receipt.ReceiptSHA256, &index.verifiedDigest} {
		prev := *field
		*field = ""
		if _, ok := status.AutomaticUpdate(image, "1.37.2", autoAMD64, now); ok {
			t.Fatal("an incomplete or mismatched qualification was admitted")
		}
		*field = prev
	}
	if _, ok := status.AutomaticUpdate(image, "1.37.2", autoAMD64, receipt.ExpiresAt); ok {
		t.Fatal("an expired receipt was accepted")
	}
	index.GeneratedAt = now.Add(-MaxFeedAge)
	if _, ok := status.AutomaticUpdate(image, "1.37.2", autoAMD64, now); ok {
		t.Fatal("a cached status cannot outlive its qualification index")
	}
	receipt.Mode, receipt.GuardVersion = "standard", ""

	// Expired receipt is rejected.
	status.qualification.Entries[0].ExpiresAt = time.Now().Add(-time.Minute)
	if got := status.EvaluateWithQualification("ghcr.io/dani-garcia/vaultwarden@"+old, "1.37.2", askAMD64); got.LatestTested != nil {
		t.Fatal("expired receipt accepted")
	}
}
