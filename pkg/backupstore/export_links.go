package backupstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	DefaultExportLinkTTL  = 15 * time.Minute
	MinExportLinkTTL      = time.Minute
	MaxExportLinkTTL      = 60 * time.Minute
	DefaultExportPageSize = 100
	MaxExportPageSize     = 500
	internalControlPrefix = ".kombify/"
)

var (
	ErrInvalidExportRequest  = errors.New("invalid backup export request")
	ErrExportObjectForbidden = errors.New("backup export object forbidden")
)

type ExportObject struct {
	Key          string
	SizeBytes    int64
	ETag         string
	LastModified time.Time
}
type SignedDownload struct {
	Key          string
	Method       string
	URL          string
	ExpiresAt    time.Time
	SizeBytes    int64
	ETag         string
	LastModified time.Time
}
type ExportListOptions struct {
	Prefix            string
	ContinuationToken string
	MaxKeys           int32
}
type ExportPage struct {
	Bucket                string
	Objects               []ExportObject
	NextContinuationToken string
	Truncated             bool
}
type SignedExportPage struct {
	Bucket                string
	Links                 []SignedDownload
	NextContinuationToken string
	Truncated             bool
}

type s3ExportListAPI interface{ s3.ListObjectsV2APIClient }
type s3ExportPresignAPI interface {
	PresignGetObject(context.Context, *s3.GetObjectInput, ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}
type ExportSigner struct {
	listClient   s3ExportListAPI
	presigner    s3ExportPresignAPI
	pinnedBucket string
	// pinnedStackID and pinnedNodeRef name the one store this signer may
	// sign for; a request for another stack is refused even though the
	// bucket itself is pinned.
	pinnedStackID string
	pinnedNodeRef string
	endpointHost  string
	now           func() time.Time
}

// NewExportSignerForCustody creates a read-only presigner pinned to one stack's
// managed bucket using that stack's encrypted custody credentials. This is the
// default signer for customer-facing Terms §17.2 export downloads because
// generated URLs carry only the per-stack R2 token, never account-wide admin
// credentials.
func NewExportSignerForCustody(_ context.Context, custody Credentials) (*ExportSigner, error) {
	custody = normalizeCredentials(custody)
	if err := validateCredentials(custody); err != nil {
		return nil, err
	}
	if !isBucketOf(custody.Bucket, custody.StackID, custody.NodeRef) {
		return nil, ErrInvalidCustody
	}
	signer, err := newExportSigner(custody.Endpoint, custody.AccessKeyID, custody.SecretAccessKey, custody.Bucket)
	if err != nil {
		return nil, err
	}
	signer.pinnedStackID, signer.pinnedNodeRef = custody.StackID, custody.NodeRef
	return signer, nil
}

// ExportSignerFromEnv creates a staff/recovery read-only presigner pinned to a
// single verified stackID using the platform R2 admin credentials. Use
// NewExportSignerForCustody whenever per-stack custody credentials are active;
// this constructor is strictly for staff-authorized or revoked-token recovery
// inside an active export window because X-Amz-Credential embeds the configured
// access key ID.
func ExportSignerFromEnv(accountID, jurisdiction, stackID string) (*ExportSigner, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, errors.New("backupstore export requires CLOUDFLARE_ACCOUNT_ID")
	}
	access, secret := strings.TrimSpace(os.Getenv("R2_ACCESS_KEY_ID")), strings.TrimSpace(os.Getenv("R2_SECRET_ACCESS_KEY"))
	if access == "" || secret == "" {
		return nil, errors.New("backupstore export requires R2_ACCESS_KEY_ID and R2_SECRET_ACCESS_KEY")
	}
	expected, err := S3EndpointFor(accountID, jurisdiction)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("R2_ENDPOINT")), "/")
	if endpoint == "" {
		endpoint = expected
	} else if !sameS3Host(endpoint, expected) {
		return nil, errors.New("backupstore export: R2_ENDPOINT addresses a different R2 jurisdiction")
	}
	return NewAdminExportSigner(endpoint, access, secret, stackID)
}

// NewAdminExportSigner creates a read-only presigner pinned to one stackID
// against an explicit HTTPS R2 endpoint. Intended only for staff/recovery
// export flows when per-stack custody credentials are no longer active.
func NewAdminExportSigner(endpoint, accessKey, secretKey, stackID string) (*ExportSigner, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	stackID = strings.TrimSpace(stackID)
	if stackID == "" {
		return nil, ErrInvalidExportRequest
	}
	bucket := BucketName(stackID)
	if !strings.HasPrefix(bucket, bucketPrefix) {
		return nil, ErrInvalidExportRequest
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || strings.TrimSpace(accessKey) == "" || strings.TrimSpace(secretKey) == "" {
		return nil, ErrInvalidExportRequest
	}
	signer, err := newExportSigner("https://"+parsed.Host, accessKey, secretKey, bucket)
	if err != nil {
		return nil, err
	}
	signer.pinnedStackID = stackID
	return signer, nil
}

func newExportSigner(endpoint, accessKey, secretKey, pinnedBucket string) (*ExportSigner, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil {
		return nil, ErrInvalidExportRequest
	}
	client := s3.New(s3.Options{Region: "auto", Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")), BaseEndpoint: aws.String(endpoint), UsePathStyle: true})
	return &ExportSigner{
		listClient:   client,
		presigner:    s3.NewPresignClient(client),
		pinnedBucket: pinnedBucket,
		endpointHost: strings.ToLower(parsed.Host),
		now:          time.Now,
	}, nil
}

func (s *ExportSigner) resolveExportBucket(stackID string) (string, error) {
	stackID = strings.TrimSpace(stackID)
	if stackID == "" {
		return "", ErrInvalidExportRequest
	}
	// A pinned signer only ever signs its own bucket (one server's store of
	// the stack) and only for that stack; the derived name is the fallback
	// for an unpinned signer.
	if s.pinnedBucket != "" {
		if s.pinnedStackID != "" && stackID != s.pinnedStackID {
			return "", ErrInvalidExportRequest
		}
		return s.pinnedBucket, nil
	}
	bucket := BucketName(stackID)
	if !strings.HasPrefix(bucket, bucketPrefix) {
		return "", ErrInvalidExportRequest
	}
	return bucket, nil
}
func validateExportTTL(ttl time.Duration) (time.Duration, error) {
	if ttl == 0 {
		return DefaultExportLinkTTL, nil
	}
	if ttl < MinExportLinkTTL || ttl > MaxExportLinkTTL {
		return 0, ErrInvalidExportRequest
	}
	return ttl, nil
}
func validateExportKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return ErrInvalidExportRequest
	}
	return validateExportPath(key, false)
}
func validateExportPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	return validateExportPath(prefix, true)
}
func validateExportPath(raw string, allowTrailingSlash bool) error {
	if strings.TrimSpace(raw) == "" || len(raw) > 1024 || !utf8.ValidString(raw) || strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") {
		return ErrExportObjectForbidden
	}
	for _, c := range raw {
		if c < 0x20 || c == 0x7f || (c >= 0x80 && c <= 0x9f) || unicode.Is(unicode.Bidi_Control, c) {
			return ErrExportObjectForbidden
		}
	}
	check := raw
	if allowTrailingSlash {
		check = strings.TrimSuffix(check, "/")
		if check == "" {
			return ErrExportObjectForbidden
		}
	}
	for _, part := range strings.Split(check, "/") {
		if part == "" || part == "." || part == ".." {
			return ErrExportObjectForbidden
		}
	}
	if strings.HasPrefix(check, internalControlPrefix) || check == strings.TrimSuffix(internalControlPrefix, "/") {
		return ErrExportObjectForbidden
	}
	return nil
}
func attachmentDisposition(key string) string {
	var b strings.Builder
	for _, c := range path.Base(key) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" || name == "." || name == ".." {
		name = "backup-object"
	}
	return fmt.Sprintf("attachment; filename=%q", name)
}

// ListObjects returns one page of exportable objects. ETags retain the exact
// representation returned by S3. Internal `.kombify/` control-plane sentinel
// keys sort before most customer keys and are filtered out, so a page may
// contain zero objects while Truncated is true; callers must continue paging
// with NextContinuationToken until Truncated is false.
func (s *ExportSigner) ListObjects(ctx context.Context, stackID string, opts ExportListOptions) (ExportPage, error) {
	if s == nil || s.listClient == nil {
		return ExportPage{}, ErrInvalidExportRequest
	}
	bucket, err := s.resolveExportBucket(stackID)
	if err != nil {
		return ExportPage{}, err
	}
	if err := validateExportPrefix(opts.Prefix); err != nil {
		return ExportPage{}, err
	}
	if opts.MaxKeys == 0 {
		opts.MaxKeys = DefaultExportPageSize
	}
	if opts.MaxKeys < 0 || opts.MaxKeys > MaxExportPageSize {
		return ExportPage{}, ErrInvalidExportRequest
	}
	input := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), MaxKeys: aws.Int32(opts.MaxKeys)}
	if opts.Prefix != "" {
		input.Prefix = aws.String(opts.Prefix)
	}
	if opts.ContinuationToken != "" {
		input.ContinuationToken = aws.String(opts.ContinuationToken)
	}
	result, err := s.listClient.ListObjectsV2(ctx, input)
	if err != nil {
		if isNoSuchBucket(err) {
			return ExportPage{}, ErrBucketMissing
		}
		return ExportPage{}, fmt.Errorf("list export objects: %w", err)
	}
	if result == nil {
		return ExportPage{}, errors.New("list export objects: empty response")
	}
	page := ExportPage{Bucket: bucket, Objects: []ExportObject{}, NextContinuationToken: aws.ToString(result.NextContinuationToken), Truncated: aws.ToBool(result.IsTruncated)}
	for _, object := range result.Contents {
		key := aws.ToString(object.Key)
		if validateExportKey(key) != nil {
			continue
		}
		page.Objects = append(page.Objects, ExportObject{Key: key, SizeBytes: aws.ToInt64(object.Size), ETag: aws.ToString(object.ETag), LastModified: aws.ToTime(object.LastModified)})
	}
	return page, nil
}
func (s *ExportSigner) PresignDownload(ctx context.Context, stackID, key string, ttl time.Duration) (SignedDownload, error) {
	return s.presignDownload(ctx, stackID, key, ttl, time.Time{})
}

// An archive can have less than one minute left. Keep the public TTL limits
// for export requests and only shorten an already valid TTL here.
func (s *ExportSigner) presignDownload(ctx context.Context, stackID, key string, ttl time.Duration, until time.Time) (SignedDownload, error) {
	if s == nil || s.presigner == nil || s.now == nil {
		return SignedDownload{}, ErrInvalidExportRequest
	}
	bucket, err := s.resolveExportBucket(stackID)
	if err != nil {
		return SignedDownload{}, err
	}
	if err := validateExportKey(key); err != nil {
		return SignedDownload{}, err
	}
	ttl, err = validateExportTTL(ttl)
	if err != nil {
		return SignedDownload{}, err
	}
	now := s.now().UTC()
	if !until.IsZero() {
		ttl = min(ttl, until.Truncate(time.Second).Sub(now.Truncate(time.Second)))
	}
	// The SDK timestamps the signature itself. If it crossed a second
	// boundary, sign once more with the actual remaining time.
	for attempt := 0; attempt < 2 && ttl > 0; attempt++ {
		signed, err := s.signedObject(ctx, bucket, key, ttl)
		if err != nil {
			return SignedDownload{}, err
		}
		expires := now.Add(ttl)
		if !until.IsZero() {
			issued, err := time.Parse("20060102T150405Z", signed.Query().Get("X-Amz-Date"))
			if err != nil {
				return SignedDownload{}, ErrNotRetained
			}
			expires = issued.Add(ttl)
			if expires.After(until) {
				ttl = until.Truncate(time.Second).Sub(issued)
				continue
			}
			if !expires.After(s.now()) {
				return SignedDownload{}, ErrNotRetained
			}
		}
		return SignedDownload{Key: key, Method: http.MethodGet, URL: signed.String(), ExpiresAt: expires}, nil
	}
	return SignedDownload{}, ErrNotRetained
}

func (s *ExportSigner) signedObject(ctx context.Context, bucket, key string, ttl time.Duration) (*url.URL, error) {
	signed, err := s.presigner.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ResponseContentDisposition: aws.String(attachmentDisposition(key))}, func(o *s3.PresignOptions) { o.Expires = ttl })
	if err != nil {
		return nil, errors.New("presign backup export object failed")
	}
	if signed == nil || !strings.EqualFold(signed.Method, http.MethodGet) {
		return nil, errors.New("presign backup export object: invalid presigned method")
	}
	parsed, err := url.Parse(signed.URL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil {
		return nil, errors.New("presign backup export object: invalid URL")
	}
	if s.endpointHost != "" && !strings.EqualFold(parsed.Host, s.endpointHost) {
		return nil, errors.New("presign backup export object: unexpected host")
	}
	if !strings.HasPrefix(parsed.Path, "/"+bucket+"/") {
		return nil, errors.New("presign backup export object: unexpected bucket path")
	}
	return parsed, nil
}

func (s *ExportSigner) PresignExportPage(ctx context.Context, stackID string, opts ExportListOptions, ttl time.Duration) (SignedExportPage, error) {
	ttl, err := validateExportTTL(ttl)
	if err != nil {
		return SignedExportPage{}, err
	}
	page, err := s.ListObjects(ctx, stackID, opts)
	if err != nil {
		return SignedExportPage{}, err
	}
	result := SignedExportPage{Bucket: page.Bucket, Links: []SignedDownload{}, NextContinuationToken: page.NextContinuationToken, Truncated: page.Truncated}
	for _, object := range page.Objects {
		link, err := s.PresignDownload(ctx, stackID, object.Key, ttl)
		if err != nil {
			return SignedExportPage{}, err
		}
		link.SizeBytes, link.ETag, link.LastModified = object.SizeBytes, object.ETag, object.LastModified
		result.Links = append(result.Links, link)
	}
	return result, nil
}
