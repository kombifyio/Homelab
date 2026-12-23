package backupstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ErrStoreEmpty: the store holds nothing, or is not there any more.
var ErrStoreEmpty = errors.New("the store of the home is empty")

// ReadAccess may read one store until ExpiresAt. It cannot write, delete or
// reach another store. The secret lives only in memory.
type ReadAccess struct {
	TokenID         string
	AccessKeyID     string
	SecretAccessKey string
	ExpiresAt       time.Time
}

// IssueReadAccess mints read-only access to one existing store that the
// provider itself ends after lifetime.
func (c *Client) IssueReadAccess(ctx context.Context, bucket, endpoint string, lifetime time.Duration) (ReadAccess, error) {
	if !strings.HasPrefix(bucket, bucketPrefix) || lifetime <= 0 {
		return ReadAccess{}, fmt.Errorf("%w: read access needs a managed store and a lifetime", ErrInvalidCustody)
	}
	jurisdiction := ""
	for _, candidate := range []string{c.cfg.Jurisdiction, JurisdictionEU, JurisdictionDefault} {
		if expected, err := S3EndpointFor(c.cfg.AccountID, candidate); err == nil && expected == strings.TrimRight(endpoint, "/") {
			jurisdiction = candidate
			break
		}
	}
	if jurisdiction == "" {
		return ReadAccess{}, errors.New("the store lies outside the configured provider account")
	}
	readID, _, err := c.resolvePermissionGroups(ctx)
	if err != nil {
		return ReadAccess{}, err
	}
	expires := time.Now().UTC().Add(lifetime).Truncate(time.Second)
	id, value, err := c.createScopedToken(ctx, "homelab-home-restore-"+bucket, jurisdiction, bucket, []string{readID}, expires)
	if err != nil {
		return ReadAccess{}, err
	}
	digest := sha256.Sum256([]byte(value))
	return ReadAccess{TokenID: id, AccessKeyID: id, SecretAccessKey: hex.EncodeToString(digest[:]), ExpiresAt: expires}, nil
}

// AwaitReadAccess waits until the provider accepts new read access: a fresh
// token is refused for a short while.
func AwaitReadAccess(ctx context.Context, bucket, endpoint string, access ReadAccess) error {
	client := s3.New(s3.Options{
		Region: "auto", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(access.AccessKeyID, access.SecretAccessKey, ""),
	})
	deadline := time.Now().Add(credentialPropagationBudget)
	for {
		found, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), MaxKeys: aws.Int32(1)})
		if err == nil {
			if len(found.Contents) == 0 {
				return ErrStoreEmpty
			}
			return nil
		}
		var missing *types.NoSuchBucket
		if errors.As(err, &missing) {
			return ErrStoreEmpty
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("read the store of the home: %w", err)
		}
		if err := sleepContext(ctx, credentialPropagationPoll); err != nil {
			return err
		}
	}
}
