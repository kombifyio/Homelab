package backupstore

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type fakeTargetObjectAPI struct {
	calls       []string
	written     []byte
	readPayload []byte
	headErr     error
	deleteErr   error
	putErrs     []error
}

func (f *fakeTargetObjectAPI) PutObject(_ context.Context, input *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.calls = append(f.calls, "put:"+aws.ToString(input.Bucket)+":"+aws.ToString(input.Key))
	if len(f.putErrs) > 0 {
		err := f.putErrs[0]
		f.putErrs = f.putErrs[1:]
		return nil, err
	}
	f.written, _ = io.ReadAll(input.Body)
	return &s3.PutObjectOutput{}, nil
}
func (f *fakeTargetObjectAPI) GetObject(_ context.Context, input *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.calls = append(f.calls, "get:"+aws.ToString(input.Bucket)+":"+aws.ToString(input.Key))
	payload := f.readPayload
	if payload == nil {
		payload = f.written
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(payload))}, nil
}
func (f *fakeTargetObjectAPI) DeleteObject(_ context.Context, input *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.calls = append(f.calls, "delete:"+aws.ToString(input.Bucket)+":"+aws.ToString(input.Key))
	return &s3.DeleteObjectOutput{}, f.deleteErr
}
func (f *fakeTargetObjectAPI) HeadObject(_ context.Context, input *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.calls = append(f.calls, "head:"+aws.ToString(input.Bucket)+":"+aws.ToString(input.Key))
	return nil, f.headErr
}

func TestTargetVerifierFailsOnContentMismatchAndCleansUp(t *testing.T) {
	client := &fakeTargetObjectAPI{readPayload: []byte("wrong")}
	verifier := &TargetVerifier{client: client, now: time.Now, random: bytes.NewReader(bytes.Repeat([]byte{0x1}, attestationPayloadBytes))}
	_, err := verifier.Verify(context.Background(), testCredentials(), testCustodyEvidence())
	if err == nil || !strings.Contains(err.Error(), "content mismatch") {
		t.Fatalf("expected mismatch, got %v", err)
	}
	if len(client.calls) != 3 || !strings.HasPrefix(client.calls[2], "delete:") {
		t.Fatalf("failed sentinel was not cleaned up: %v", client.calls)
	}
}

func testCustodyEvidence() CustodyEvidence {
	return CustodyEvidence{BindingEvidence: []byte("binding"), TargetEvidence: []byte("target"), ObservedAt: time.Date(2026, 8, 6, 10, 0, 0, 0, time.UTC)}
}
