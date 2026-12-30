package backupstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// HomeAssistantArchive uses the existing scoped backup target credentials. It
// has no delete/overwrite API: original migration archives are retained until they
// were released (copy_release.go).
type HomeAssistantArchive struct {
	client *s3.Client
	bucket string
	target string
	// Managed store custody coordinates; empty for a person's own assigned store.
	tenantID, stackID, storeRef, identity string
	// single is the largest archive sent in one request, part the size of each
	// request above it.
	single, part int64
	// Managed stores must admit each request that can make an archive
	// visible. A person's own storage has no such dependency.
	admit func(context.Context) error
}

// storeIdentity names one filling of a managed store. Its random repository
// password stays through every new write token and goes with the store when a
// former one is kept or put back. A store that was emptied gets another password,
// also under the same store ref and bucket name. The digest does not reveal the
// password; without one there is no identity.
func storeIdentity(repositoryPassword string) string {
	if repositoryPassword == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(repositoryPassword))
	mac.Write([]byte("kombify/managed-store-identity/v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// CopyGenerationBinding pins one exact store custody generation to one tenant,
// home, owner, store ref, normalized target and store identity without exposing
// clear owner IDs, bucket names or credentials. The write token is no part of
// it: a new one opens the same copies, and admission checks it for every write.
func CopyGenerationBinding(tenantID, stackID, ownerID, storeRef, target, identity string) string {
	if tenantID == "" || stackID == "" || ownerID == "" || storeRef == "" || target == "" || identity == "" {
		return ""
	}
	raw, _ := json.Marshal([]string{tenantID, stackID, ownerID, storeRef, target, identity})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// GenerationBinding returns the confirmed store-generation binding for this
// managed archive and owner, or "" for an assigned store.
func (a *HomeAssistantArchive) GenerationBinding(ownerID string) string {
	if a == nil {
		return ""
	}
	return CopyGenerationBinding(a.tenantID, a.stackID, ownerID, a.storeRef, a.target, a.identity)
}

// managedUpload bounds one request into a store kombify keeps. With the minute a
// revoked key may still be accepted it ends before the store has rested
// (WriteQuiet). Every part and the end of an upload in parts ask for access anew.
const managedUpload = 45 * time.Minute

// Common stores end one upload at 5 GiB and take at most 10,000 parts.
const (
	archiveSingleUpload = 4 << 30
	archivePart         = 256 << 20
)

type ArchiveReceipt struct {
	ObjectKey string `json:"object_key"`
	SHA256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
	// ETag is what the store called the object while exactly these bytes were read
	// back. Another content under the same key and of the same size has another.
	ETag string `json:"etag,omitempty"`
}

func (r ArchiveReceipt) valid() error {
	if !strings.HasPrefix(r.ObjectKey, "home-assistant/migrations/") || strings.Contains(r.ObjectKey, "..") || !contentDigest.MatchString(r.SHA256) || r.Bytes <= 0 {
		return errors.New("invalid archive receipt")
	}
	return nil
}

func (s *PostgresCustodyStore) HomeAssistantArchive(ctx context.Context, c Credentials) (*HomeAssistantArchive, error) {
	return s.homeAssistantArchive(ctx, c, -1)
}

// OpenHomeAssistantArchive opens the active managed store for a stack and pins
// archive writes and copy references to its exact custody generation.
func (s *PostgresCustodyStore) OpenHomeAssistantArchive(ctx context.Context, tenantID, stackID string) (*HomeAssistantArchive, Credentials, error) {
	stored, err := s.loadRow(ctx, tenantID, stackID, "")
	if err != nil {
		return nil, Credentials{}, err
	}
	credentials, err := s.decryptRow(stored)
	if err != nil {
		return nil, Credentials{}, err
	}
	archive, err := s.homeAssistantArchive(ctx, credentials, stored.Generation)
	return archive, credentials, err
}

func (s *PostgresCustodyStore) homeAssistantArchive(ctx context.Context, c Credentials, generation int) (*HomeAssistantArchive, error) {
	c = normalizeCredentials(c)
	if err := validateCredentials(c); err != nil {
		return nil, err
	}
	archive, err := NewAssignedHomeAssistantArchive(ctx, AssignedTarget{Endpoint: c.Endpoint, Bucket: c.Bucket, AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey})
	if err != nil {
		return nil, err
	}
	if generation >= 0 {
		storeRef := StoreRef(c.StackID, generation)
		if storeRef != "" && c.Bucket == BucketName(storeRef) {
			archive.tenantID = c.TenantID
			archive.stackID = c.StackID
			archive.storeRef = storeRef
			archive.identity = storeIdentity(c.RepositoryPassword)
		}
	}
	archive.admit = func(ctx context.Context) error {
		return s.admitArchiveWrite(ctx, c.TenantID, c.StackID, c.Bucket, c.Endpoint, c.TokenID, generation)
	}
	return archive, nil
}

// Serialize only admission with a key change, never the network transfer.
// The store row stays through a generation change. A crashed writer needs
// no cleanup and cannot race a later inspection of an apparently empty bucket.
func (s *PostgresCustodyStore) admitArchiveWrite(ctx context.Context, tenant, stack, bucket, endpoint, access string, generation int) error {
	return s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM stacks WHERE tenant_id=$1 AND id=$2 FOR SHARE`, tenant, stack); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE stack_backup_stores o
			SET copies_write_until = GREATEST(copies_write_until, clock_timestamp() + make_interval(secs => $6))
			WHERE tenant_id=$1 AND stack_id=$2 AND node_ref='' AND bucket=$3 AND endpoint=$4 AND token_id=$5
				AND ($7 < 0 OR generation=$7)
				AND wiped_at IS NULL AND wipe_after IS NULL AND token_revoked_at IS NULL
				AND copies_home_binding='' AND copies_erasure_request=''
				AND EXISTS (SELECT 1 FROM stacks WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL)
				AND NOT EXISTS (SELECT 1 FROM stack_home_restores r
					WHERE r.tenant_id=$1 AND r.stack_id=$2 AND r.node_ref=''
					AND `+keyChangeRow+` AND r.restored_at IS NULL)`, tenant, stack, bucket, endpoint, access, WriteQuiet.Seconds(), generation)
		return recordedStoreChange(result, err)
	})
}

// Start the timeout before asking the database. Even a delayed response
// leaves the request less time than the reservation. Multipart bodies can
// take longer, so publishing their final object needs fresh admission.
func (a *HomeAssistantArchive) startWrite(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if a.admit == nil {
		return ctx, func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, managedUpload)
	if err := a.admit(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}

// AssignedTarget is an existing object store a person assigned themselves.
// kombify neither creates nor empties it. This value must never be logged.
type AssignedTarget struct {
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	Region          string `json:"region,omitempty"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// NewAssignedHomeAssistantArchive opens exactly this target over HTTPS.
func NewAssignedHomeAssistantArchive(ctx context.Context, t AssignedTarget) (*HomeAssistantArchive, error) {
	t, err := t.normalized()
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(t.AccessKeyID, t.SecretAccessKey, "")), config.WithRegion(t.Region))
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(t.Endpoint); o.UsePathStyle = true })
	return &HomeAssistantArchive{client: client, bucket: t.Bucket, target: t.digest(), single: archiveSingleUpload, part: archivePart}, nil
}

var (
	bucketName    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	contentDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	regionName    = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
)

// normalized refuses every value that could only fail after a backup was made.
func (t AssignedTarget) normalized() (AssignedTarget, error) {
	for _, field := range []*string{&t.Endpoint, &t.Bucket, &t.Region, &t.AccessKeyID, &t.SecretAccessKey} {
		*field = strings.TrimSpace(*field)
	}
	endpoint, err := url.Parse(t.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || (endpoint.Path != "" && endpoint.Path != "/") ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return t, errors.New("backup archive requires an HTTPS object target")
	}
	t.Endpoint = "https://" + strings.ToLower(endpoint.Host)
	if t.Region == "" {
		t.Region = "auto"
	}
	unprintable := func(r rune) bool { return r <= ' ' || r > '~' }
	if !bucketName.MatchString(t.Bucket) || strings.Contains(t.Bucket, "..") || !regionName.MatchString(t.Region) ||
		t.AccessKeyID == "" || t.SecretAccessKey == "" || strings.ContainsFunc(t.AccessKeyID+t.SecretAccessKey, unprintable) {
		return t, errors.New("backup archive requires a bucket and its access key")
	}
	return t, nil
}

func (t AssignedTarget) digest() string {
	sum := sha256.Sum256([]byte(strings.TrimSuffix(t.Endpoint, ":443") + "\x00" + t.Bucket))
	return hex.EncodeToString(sum[:])
}

// Target names this exact store. New access keys do not change it.
func (a *HomeAssistantArchive) Target() string { return a.target }

func archiveObjectKey(operationID string) string {
	name := sha256.Sum256([]byte(operationID))
	return "home-assistant/migrations/" + hex.EncodeToString(name[:]) + ".tar"
}

// Put downloads to a bounded temporary file to hash before conditional create.
// The bytes are already native HA encrypted backup bytes; the recovery key is
// never included in the object or its metadata. A lost PUT receipt is reconciled
// by reading the exact object and comparing its content hash, never replacing it.
func (a *HomeAssistantArchive) Put(ctx context.Context, operationID string, encrypted io.Reader) (ArchiveReceipt, error) {
	if operationID == "" || encrypted == nil {
		return ArchiveReceipt{}, errors.New("archive operation and encrypted stream required")
	}
	key := archiveObjectKey(operationID)
	f, err := os.CreateTemp("", "ha-encrypted-archive-*")
	if err != nil {
		return ArchiveReceipt{}, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(encrypted, 32*1024*1024*1024+1))
	if err != nil {
		return ArchiveReceipt{}, err
	}
	if n == 0 || n > 32*1024*1024*1024 {
		return ArchiveReceipt{}, errors.New("encrypted archive is empty or exceeds 32 GiB")
	}
	receipt := ArchiveReceipt{ObjectKey: key, SHA256: hex.EncodeToString(hash.Sum(nil)), Bytes: n}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return ArchiveReceipt{}, err
	}
	writeCtx, cancel, err := a.startWrite(ctx)
	if err != nil {
		return ArchiveReceipt{}, err
	}
	putErr := a.write(ctx, writeCtx, f, receipt)
	cancel()
	if receipt.ETag, err = a.readBack(ctx, receipt); err != nil {
		if putErr != nil {
			return ArchiveReceipt{}, errors.New("archive write unconfirmed; retained operation must be reconciled")
		}
		return ArchiveReceipt{}, err
	}
	return receipt, nil
}

// write creates the object and never replaces one, whatever its size.
func (a *HomeAssistantArchive) write(ctx, start context.Context, f *os.File, receipt ArchiveReceipt) error {
	bucket, key, metadata := aws.String(a.bucket), aws.String(receipt.ObjectKey), map[string]string{"sha256": receipt.SHA256}
	if receipt.Bytes <= a.single {
		_, err := a.client.PutObject(start, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: f, ContentLength: aws.Int64(receipt.Bytes), IfNoneMatch: aws.String("*"), Metadata: metadata})
		return err
	}
	// The condition counts only at the end. An object that is already there is
	// compared by the caller, so its parts need not travel first.
	if _, err := a.client.HeadObject(start, &s3.HeadObjectInput{Bucket: bucket, Key: key}); err == nil {
		return errors.New("archive object already exists")
	}
	upload, err := a.client.CreateMultipartUpload(start, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: key, Metadata: metadata}, plainParts)
	if err != nil {
		return err
	}
	if err = a.writeParts(ctx, f, receipt, upload.UploadId); err != nil {
		// Unfinished parts are no object but take up room. The caller may be gone.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = a.client.AbortMultipartUpload(cleanup, &s3.AbortMultipartUploadInput{Bucket: bucket, Key: key, UploadId: upload.UploadId})
	}
	return err
}

// plainParts sends no checksum per part, which not every store accepts. The
// whole content is read back and compared afterwards.
func plainParts(o *s3.Options) {
	o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
}

func (a *HomeAssistantArchive) writeParts(ctx context.Context, f *os.File, receipt ArchiveReceipt, upload *string) error {
	bucket, key, parts := aws.String(a.bucket), aws.String(receipt.ObjectKey), []types.CompletedPart{}
	for offset := int64(0); offset < receipt.Bytes; offset += a.part {
		length := min(a.part, receipt.Bytes-offset)
		number := aws.Int32(int32(len(parts) + 1)) // #nosec G115 -- 32 GiB make 128 parts
		sent, err := a.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: bucket, Key: key, UploadId: upload, PartNumber: number,
			Body: io.NewSectionReader(f, offset, length), ContentLength: aws.Int64(length)}, plainParts)
		if err != nil {
			return err
		}
		parts = append(parts, types.CompletedPart{ETag: sent.ETag, PartNumber: number})
	}
	ctx, cancel, err := a.startWrite(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	_, err = a.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: bucket, Key: key, UploadId: upload,
		IfNoneMatch: aws.String("*"), MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}, plainParts)
	return err
}

func (a *HomeAssistantArchive) Open(ctx context.Context, receipt ArchiveReceipt) (io.ReadCloser, error) {
	out, err := a.object(ctx, receipt)
	if err != nil {
		return nil, err
	}
	return out.Body, nil
}

func (a *HomeAssistantArchive) object(ctx context.Context, receipt ArchiveReceipt) (*s3.GetObjectOutput, error) {
	if err := receipt.valid(); err != nil {
		return nil, err
	}
	out, err := a.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(receipt.ObjectKey)})
	if err != nil {
		return nil, errors.New("retained archive unavailable")
	}
	return out, nil
}

func (a *HomeAssistantArchive) Verify(ctx context.Context, receipt ArchiveReceipt) error {
	_, err := a.readBack(ctx, receipt)
	return err
}

// readBack compares the whole content and answers the ETag it was read under.
func (a *HomeAssistantArchive) readBack(ctx context.Context, receipt ArchiveReceipt) (string, error) {
	out, err := a.object(ctx, receipt)
	if err != nil {
		return "", err
	}
	defer out.Body.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(out.Body, receipt.Bytes+1))
	if err != nil {
		return "", err
	}
	if n != receipt.Bytes || hex.EncodeToString(h.Sum(nil)) != receipt.SHA256 {
		return "", errors.New("retained archive content does not match source digest")
	}
	return aws.ToString(out.ETag), nil
}

// ErrArchiveMissing says that the store answered and does not hold this copy.
var ErrArchiveMissing = errors.New("the store does not hold this copy")

// archiveLinkTTL is the maximum time in which to start a download. The
// signature ends earlier when the store, plan or read access ends first.
const archiveLinkTTL = 4 * time.Minute

// SignHomeAssistantArchive links to exactly the retained copy of this operation,
// read-only and for a short time, with the stack's own access. The store must still name the object
// as when its content was read back; the size alone proves nothing. No byte is
// read here, so the digest stays the proof of a download. The link opens the copy
// for whoever holds it and must never be logged or stored.
func SignHomeAssistantArchive(ctx context.Context, c Credentials, operationID string, receipt ArchiveReceipt, until time.Time) (SignedDownload, error) {
	if err := receipt.valid(); err != nil {
		return SignedDownload{}, err
	}
	if operationID == "" || receipt.ObjectKey != archiveObjectKey(operationID) {
		return SignedDownload{}, errors.New("the receipt names the object of another operation")
	}
	signer, err := NewExportSignerForCustody(ctx, c)
	if err != nil {
		return SignedDownload{}, err
	}
	return signer.signArchive(ctx, receipt, until)
}

func (s *ExportSigner) signArchive(ctx context.Context, receipt ArchiveReceipt, until time.Time) (SignedDownload, error) {
	// Signed first, so its time runs from when the store's access was read and not
	// from after a slow answer. It leaves here only when the store holds the copy.
	link, err := s.presignDownload(ctx, s.pinnedStackID, receipt.ObjectKey, archiveLinkTTL, until)
	if err != nil {
		return SignedDownload{}, err
	}
	page, err := s.ListObjects(ctx, s.pinnedStackID, ExportListOptions{Prefix: receipt.ObjectKey, MaxKeys: 1})
	if errors.Is(err, ErrBucketMissing) {
		return SignedDownload{}, ErrArchiveMissing
	}
	if err != nil {
		// The cause names the store and the object.
		return SignedDownload{}, errors.New("retained archive unavailable")
	}
	if len(page.Objects) != 1 || page.Objects[0].Key != receipt.ObjectKey || page.Objects[0].SizeBytes != receipt.Bytes ||
		receipt.ETag == "" || page.Objects[0].ETag != receipt.ETag {
		return SignedDownload{}, ErrArchiveMissing
	}
	if !s.now().Before(link.ExpiresAt) {
		return SignedDownload{}, ErrNotRetained
	}
	link.SizeBytes = receipt.Bytes
	return link, nil
}
