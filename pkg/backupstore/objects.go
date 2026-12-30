package backupstore

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// retainedCopies is where the only copies of a person's Home Assistant lie. A
// store that holds one is emptied only once its copies were released (copy_release.go).
const retainedCopies = "home-assistant/migrations/"

// ErrRetainedCopy stops the emptying of every store of a home: one of them
// holds a Home Assistant copy, or one may still be on its way there.
var ErrRetainedCopy = errors.New("a retained Home Assistant copy keeps the stores of this home")

// s3ObjectAPI is the slice of the S3 client the purger uses; faked in tests.
type s3ObjectAPI interface {
	s3.ListObjectsV2APIClient
	s3.ListMultipartUploadsAPIClient
	DeleteObjects(ctx context.Context, params *s3.DeleteObjectsInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
}

// S3Purger empties managed backup buckets through the R2 S3 API using the
// platform's account-level admin S3 credentials. The encrypted per-stack
// custody is reserved for authenticated stack operations and is not coupled
// to this control-plane-last cleanup path.
type S3Purger struct {
	client s3ObjectAPI
}

// S3PurgerFromEnv builds the purger from the platform R2 admin credentials.
// The jurisdiction must match the one the buckets were created in: an
// EU-jurisdiction bucket is not reachable through the default endpoint, so a
// purger built against the wrong jurisdiction silently finds nothing to
// delete and leaves customer objects behind.
func S3PurgerFromEnv(accountID, jurisdiction string) (*S3Purger, error) {
	accessKey := strings.TrimSpace(os.Getenv("R2_ACCESS_KEY_ID"))
	secretKey := strings.TrimSpace(os.Getenv("R2_SECRET_ACCESS_KEY"))
	if accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("backupstore purge requires R2_ACCESS_KEY_ID and R2_SECRET_ACCESS_KEY")
	}
	expected, err := S3EndpointFor(accountID, jurisdiction)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimSpace(os.Getenv("R2_ENDPOINT"))
	if endpoint == "" {
		return NewS3Purger(expected, accessKey, secretKey)
	}
	// R2_ENDPOINT is a shared operator override and is currently set to the
	// default jurisdiction. Letting it win silently would point the purger at
	// a jurisdiction the buckets are not in, where every list returns empty
	// and the wipe reports success while leaving customer objects behind.
	// A mismatch is a configuration error, not a preference.
	if !sameS3Host(endpoint, expected) {
		return nil, fmt.Errorf(
			"backupstore purge: R2_ENDPOINT addresses a different R2 jurisdiction than %q; unset it or align it with the configured jurisdiction",
			jurisdiction)
	}
	return NewS3Purger(endpoint, accessKey, secretKey)
}

// sameS3Host compares two R2 endpoints by host, so a trailing slash or a
// scheme difference does not read as a jurisdiction mismatch.
func sameS3Host(candidate, expected string) bool {
	parse := func(value string) string {
		value = strings.TrimSpace(value)
		if !strings.Contains(value, "://") {
			value = "https://" + value
		}
		parsed, err := url.Parse(value)
		if err != nil {
			return ""
		}
		return strings.ToLower(parsed.Host)
	}
	candidateHost, expectedHost := parse(candidate), parse(expected)
	return candidateHost != "" && candidateHost == expectedHost
}

func NewS3Purger(endpoint, accessKey, secretKey string) (*S3Purger, error) {
	awsCfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
		config.WithRegion("auto"),
	)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})
	return &S3Purger{client: client}, nil
}

// CheckKeyChange is read-only. Check the original jurisdiction and the
// stack's bucket before using the platform's store inventory. An empty
// answer from a different jurisdiction is not evidence about this store.
func (c *Client) CheckKeyChange(ctx context.Context, stackID, bucket, endpoint string) error {
	if stackID == "" || !isBucketOf(bucket, stackID, "") || strings.TrimSuffix(endpoint, "/") != c.S3Endpoint() {
		return ErrInvalidCustody
	}
	objects, err := S3PurgerFromEnv(c.cfg.AccountID, c.cfg.Jurisdiction)
	if err != nil {
		return err
	}
	return objects.CheckRetained(ctx, bucket)
}

// CheckRetained only reads. It answers nil when the store says that it holds no
// Home Assistant copy and that none is being uploaded in parts, or that the
// bucket does not exist. Anything it cannot read clearly is an error.
func (p *S3Purger) CheckRetained(ctx context.Context, bucket string) error {
	held, err := p.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(retainedCopies), MaxKeys: aws.Int32(1)})
	if isNoSuchBucket(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look for retained copies: %w", err)
	}
	if held != nil && len(held.Contents) > 0 && strings.HasPrefix(aws.ToString(held.Contents[0].Key), retainedCopies) {
		return ErrRetainedCopy
	}
	if held == nil || len(held.Contents) > 0 || aws.ToBool(held.IsTruncated) {
		return errors.New("look for retained copies: the store gave no clear answer")
	}
	return p.CheckUnfinished(ctx, bucket)
}

// CheckUnfinished only reads. It answers nil when no copy is being uploaded in
// parts, or the bucket does not exist. A release says nothing about a copy that
// is not complete, so one keeps the store until the provider ends the upload.
func (p *S3Purger) CheckUnfinished(ctx context.Context, bucket string) error {
	running, err := p.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket), Prefix: aws.String(retainedCopies), MaxUploads: aws.Int32(1)})
	if isNoSuchBucket(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look for running copies: %w", err)
	}
	if running != nil && len(running.Uploads) > 0 && strings.HasPrefix(aws.ToString(running.Uploads[0].Key), retainedCopies) {
		return fmt.Errorf("%w: an upload is not finished", ErrRetainedCopy)
	}
	if running == nil || len(running.Uploads) > 0 || aws.ToBool(running.IsTruncated) {
		return errors.New("look for running copies: the store gave no clear answer")
	}
	return nil
}

// PurgeBucket deletes every object in the bucket in batches. A missing
// bucket is treated as already purged. It looks for retained copies before the
// first deletion and again on every page, because one may arrive in between.
// The provider refuses to delete a bucket that is not empty, so one that arrives
// after the last page leaves the store open too.
func (p *S3Purger) PurgeBucket(ctx context.Context, bucket string) error {
	if err := p.CheckRetained(ctx, bucket); err != nil {
		return err
	}
	return p.purge(ctx, bucket, false)
}

// PurgeReleased is PurgeBucket for a store whose copies were released.
func (p *S3Purger) PurgeReleased(ctx context.Context, bucket string) error {
	if err := p.CheckUnfinished(ctx, bucket); err != nil {
		return err
	}
	return p.purge(ctx, bucket, true)
}

func (p *S3Purger) purge(ctx context.Context, bucket string, released bool) error {
	paginator := s3.NewListObjectsV2Paginator(p.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			if isNoSuchBucket(err) {
				return nil
			}
			return fmt.Errorf("list objects: %w", err)
		}
		if len(page.Contents) == 0 {
			continue
		}
		objects := make([]types.ObjectIdentifier, 0, len(page.Contents))
		for _, object := range page.Contents {
			if !released && strings.HasPrefix(aws.ToString(object.Key), retainedCopies) {
				return ErrRetainedCopy
			}
			objects = append(objects, types.ObjectIdentifier{Key: object.Key})
		}
		out, err := p.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return fmt.Errorf("delete objects: %w", err)
		}
		// Quiet mode reports failures ONLY through the Errors slice — a
		// partial batch failure must abort the wipe (bucket deletion would
		// fail on the leftovers, or worse, backups would silently survive).
		if out != nil && len(out.Errors) > 0 {
			first := out.Errors[0]
			return fmt.Errorf("failed to delete %d object(s) in %s, first: %s (%s)",
				len(out.Errors), bucket, aws.ToString(first.Key), aws.ToString(first.Message))
		}
	}
	return nil
}

func isNoSuchBucket(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NoSuchBucket")
}
