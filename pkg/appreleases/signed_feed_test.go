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
