// Package backupstore provisions and destroys per-stack kombify-managed R2
// backup stores: one bucket `skbk-<stack_id>` plus one bucket-scoped
// Cloudflare API token whose S3 credentials are handed to the node by value
// inside the backup runtime action (see addons/backup kombify-r2 posture in
// kombify-StackKits — credentials never persist in specs or artifacts).
//
// S3 credential derivation follows the R2 authentication contract
// (developers.cloudflare.com/r2/api/tokens): Access Key ID = API token id,
// Secret Access Key = SHA-256 hex of the API token value.
package backupstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/logger"
)

const (
	defaultBaseURL = "https://api.cloudflare.com/client/v4"

	// bucketPrefix is the release-defined naming scheme for managed backup
	// buckets (photo-vault plan decision 2026-07-08).
	bucketPrefix = "skbk-"

	permissionGroupItemRead  = "Workers R2 Storage Bucket Item Read"
	permissionGroupItemWrite = "Workers R2 Storage Bucket Item Write"

	// JurisdictionEU is the jurisdiction managed backup stores are created in.
	// Customer backup bytes are EU-resident (plan
	// internal/plans/2026-09-18-storage-and-backup-implementation.md §2.4), and
	// R2 fixes a bucket's jurisdiction at creation: it cannot be changed
	// afterwards, only re-created elsewhere and copied.
	JurisdictionEU = "eu"
	// JurisdictionDefault addresses buckets created before the EU jurisdiction
	// was pinned. It exists so those buckets stay reachable for census and
	// cleanup; it is never the resolved value of an unset configuration.
	JurisdictionDefault = "default"

	// jurisdictionHeader selects the jurisdiction on R2 REST bucket endpoints
	// (developers.cloudflare.com/api R2 buckets create/delete).
	jurisdictionHeader = "cf-r2-jurisdiction"
)

// normalizeJurisdiction resolves a configured R2 jurisdiction against the
// values Cloudflare accepts. An unset value resolves to eu, never to default:
// the failure mode of forgetting to configure a jurisdiction must be
// EU-resident, not silently outside the EU.
func normalizeJurisdiction(value string) (string, error) {
	switch resolved := strings.ToLower(strings.TrimSpace(value)); resolved {
	case "":
		return JurisdictionEU, nil
	case JurisdictionEU, JurisdictionDefault, "us", "fedramp", "fedramp-high":
		return resolved, nil
	default:
		return "", fmt.Errorf("backupstore: unsupported R2 jurisdiction %q", value)
	}
}

// S3EndpointFor builds the S3-compatible R2 endpoint for a jurisdiction.
// Only the default jurisdiction is addressed without a host segment; every
// other jurisdiction inserts its own
// (developers.cloudflare.com/r2/reference/data-location).
func S3EndpointFor(accountID, jurisdiction string) (string, error) {
	resolved, err := normalizeJurisdiction(jurisdiction)
	if err != nil {
		return "", err
	}
	if resolved == JurisdictionDefault {
		return fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID), nil
	}
	return fmt.Sprintf("https://%s.%s.r2.cloudflarestorage.com", accountID, resolved), nil
}

// Config carries the Cloudflare control credentials used to provision
// per-stack stores. These are platform credentials (provider-sourced env),
// distinct from the per-stack tokens this package creates.
type Config struct {
	AccountID string
	// APIToken must be allowed to manage R2 buckets and account API tokens.
	APIToken string
	// BaseURL overrides the Cloudflare API endpoint in tests.
	BaseURL string
	// HTTPClient overrides the default client in tests.
	HTTPClient *http.Client
	// Jurisdiction is the R2 jurisdiction new buckets are created in and the
	// one existing buckets are addressed through. Empty resolves to
	// JurisdictionEU.
	Jurisdiction string
}

// FromEnv resolves the provisioning configuration. Callers treat an error as
// "managed backup store unavailable" and fail closed at the entitlement gate.
func FromEnv() (Config, error) {
	accountID := strings.TrimSpace(os.Getenv("CLOUDFLARE_ACCOUNT_ID"))
	token := strings.TrimSpace(os.Getenv("HOMELAB_BACKUPSTORE_CF_API_TOKEN"))
	if accountID == "" || token == "" {
		return Config{}, fmt.Errorf("backupstore requires CLOUDFLARE_ACCOUNT_ID and HOMELAB_BACKUPSTORE_CF_API_TOKEN")
	}
	jurisdiction, err := normalizeJurisdiction(os.Getenv("HOMELAB_BACKUPSTORE_R2_JURISDICTION"))
	if err != nil {
		return Config{}, err
	}
	return Config{AccountID: accountID, APIToken: token, Jurisdiction: jurisdiction}, nil
}

// Store is the provisioning result. SecretAccessKey travels by value only to
// the encrypted custody repository and, later, the authenticated operations
// boundary. It must never be logged or projected into StackKits documents.
type Store struct {
	Bucket          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	TokenID         string
}

// Client talks to the Cloudflare REST API.
type Client struct {
	cfg  Config
	http *http.Client
	log  *logger.Logger
}

func NewClient(cfg Config) (*Client, error) {
	if cfg.AccountID == "" || cfg.APIToken == "" {
		return nil, fmt.Errorf("backupstore client requires account id and api token")
	}
	jurisdiction, err := normalizeJurisdiction(cfg.Jurisdiction)
	if err != nil {
		return nil, err
	}
	cfg.Jurisdiction = jurisdiction
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{cfg: cfg, http: httpClient, log: logger.Get().WithComponent("backupstore")}, nil
}

var bucketNameSanitizer = regexp.MustCompile(`[^a-z0-9-]`)

// BucketName derives the managed bucket name for a stack. R2 bucket names
// are lowercase alphanumerics and dashes, max 63 characters.
func BucketName(stackID string) string {
	return BucketNameFor(stackID, "")
}

// BucketNameFor derives the managed bucket name for one server's store of a
// stack. The empty node is the stack's one server and keeps the original
// name. A named node gets "<prefix><shortened stack>-<8 hex>-<node>": the
// hash of stack id and node keeps two servers of one stack on different
// buckets however long the stack id is (the stack part alone is shortened,
// never the node part), at most 63 characters. No named bucket exists yet,
// so the scheme is free to be exact.
func BucketNameFor(stackID, nodeRef string) string {
	node := bucketNameSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(nodeRef)), "-")
	stack := bucketNameSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(stackID)), "-")
	if node == "" {
		name := bucketPrefix + stack
		if len(name) > 63 {
			name = name[:63]
		}
		return strings.TrimRight(name, "-")
	}
	digest := sha256.Sum256([]byte(strings.TrimSpace(stackID) + "/" + node))
	suffix := "-" + hex.EncodeToString(digest[:4]) + "-" + node
	budget := 63 - len(bucketPrefix) - len(suffix)
	if budget < 0 {
		budget = 0
	}
	if len(stack) > budget {
		stack = strings.TrimRight(stack[:budget], "-")
	}
	return bucketPrefix + stack + suffix
}

// SplitStackTarget splits a maintenance-enumeration target back into the
// stack id and store node it was projected from (migration 254): stack ids
// carry no '/', so the first '/' separates the node. An unsuffixed target is
// the stack's one server.
func SplitStackTarget(target string) (stackID, nodeRef string) {
	if i := strings.Index(target, "/"); i >= 0 {
		return target[:i], target[i+1:]
	}
	return target, ""
}

// StoreRef names one of the stores a home had. The first one is named after the
// stack itself; every new server of a restored home gets a store of its own, so
// what the lost server wrote is never touched by the new one.
func StoreRef(stackID string, generation int) string {
	stackID = strings.TrimSpace(stackID)
	if generation <= 0 {
		return stackID
	}
	suffix := fmt.Sprintf("-r%d", generation)
	if room := 63 - len(bucketPrefix) - len(suffix); len(stackID) > room {
		stackID = stackID[:room]
	}
	return stackID + suffix
}

// isBucketOf reports whether bucket is one of the stores of a server of a stack.
// Only the one server of a stack (its node is empty) has more than one.
func isBucketOf(bucket, stackID, nodeRef string) bool {
	if !strings.HasPrefix(bucket, bucketPrefix) {
		return false
	}
	if bucket == BucketNameFor(stackID, nodeRef) {
		return true
	}
	if strings.TrimSpace(nodeRef) != "" {
		return false
	}
	at := strings.LastIndex(bucket, "-r")
	if at < 0 {
		return false
	}
	generation, err := strconv.Atoi(bucket[at+len("-r"):])
	return err == nil && generation > 0 && bucket == BucketName(StoreRef(stackID, generation))
}

// S3Endpoint returns the account's S3-compatible R2 endpoint in the client's
// jurisdiction. It is persisted per store, so a store provisioned before the
// EU pin keeps addressing the endpoint it was created against.
func (c *Client) S3Endpoint() string {
	endpoint, err := S3EndpointFor(c.cfg.AccountID, c.cfg.Jurisdiction)
	if err != nil {
		// Unreachable: NewClient normalizes and rejects invalid values.
		return ""
	}
	return endpoint
}

// Provision ensures the bucket of one store (StoreRef) exists and mints a fresh
// bucket-scoped token. Re-provisioning issues a new token; callers revoke the previous one
// via its persisted TokenID when rotating.
func (c *Client) Provision(ctx context.Context, storeRef, nodeRef string) (*Store, error) {
	bucket := BucketNameFor(storeRef, nodeRef)
	if err := c.ensureBucket(ctx, bucket); err != nil {
		return nil, err
	}
	readID, writeID, err := c.resolvePermissionGroups(ctx)
	if err != nil {
		return nil, err
	}
	tokenID, tokenValue, err := c.createBucketToken(ctx, bucket, readID, writeID)
	if err != nil {
		return nil, err
	}
	secret := sha256.Sum256([]byte(tokenValue))
	c.log.Info("Provisioned managed backup store", "bucket", bucket, "token_id", tokenID)
	return &Store{
		Bucket:          bucket,
		Endpoint:        c.S3Endpoint(),
		AccessKeyID:     tokenID,
		SecretAccessKey: hex.EncodeToString(secret[:]),
		TokenID:         tokenID,
	}, nil
}

// RevokeToken revokes a freshly minted per-stack token. It is used to
// compensate when durable encrypted custody fails after provisioning. It does
// not delete the bucket, which may predate the failed attempt and contain data.
func (c *Client) RevokeToken(ctx context.Context, tokenID string) error {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return nil
	}
	return c.deleteToken(ctx, tokenID)
}

// Wipe destroys the control-plane side of one backup store (StoreRef): all
// objects (via the purger), the bucket, and the scoped token. It runs LAST
// in the deletion sequence so it also covers the VM-already-gone case.
func (c *Client) Wipe(ctx context.Context, storeRef, nodeRef, tokenID string, purger ObjectPurger) error {
	bucket := BucketNameFor(storeRef, nodeRef)
	if purger != nil {
		if err := purger.PurgeBucket(ctx, bucket); err != nil {
			return fmt.Errorf("purge objects in %s: %w", bucket, err)
		}
	}
	if err := c.deleteBucket(ctx, bucket); err != nil {
		return err
	}
	if tokenID != "" {
		if err := c.deleteToken(ctx, tokenID); err != nil {
			return err
		}
	}
	c.log.Info("Wiped managed backup store", "bucket", bucket, "token_id", tokenID)
	return nil
}

// ObjectPurger empties a bucket before deletion (R2 refuses to delete
// non-empty buckets). Implemented by the S3 purger; faked in tests.
type ObjectPurger interface {
	// CheckRetained reads whether the bucket may be emptied (ErrRetainedCopy).
	CheckRetained(ctx context.Context, bucket string) error
	PurgeBucket(ctx context.Context, bucket string) error
}

type cfEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*cfEnvelope, int, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// R2 bucket endpoints resolve the bucket inside a jurisdiction; without
	// this header create lands in the default jurisdiction and delete cannot
	// see an EU bucket at all. Account-scoped token endpoints do not take it.
	if strings.Contains(path, "/r2/") {
		req.Header.Set(jurisdictionHeader, c.cfg.Jurisdiction)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var envelope cfEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("cloudflare %s %s: HTTP %d with non-JSON body", method, path, resp.StatusCode)
	}
	return &envelope, resp.StatusCode, nil
}

func (envelope *cfEnvelope) errorText() string {
	parts := make([]string, 0, len(envelope.Errors))
	for _, cfErr := range envelope.Errors {
		parts = append(parts, fmt.Sprintf("%d: %s", cfErr.Code, cfErr.Message))
	}
	return strings.Join(parts, "; ")
}

func (c *Client) ensureBucket(ctx context.Context, bucket string) error {
	envelope, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/accounts/%s/r2/buckets", c.cfg.AccountID),
		map[string]string{"name": bucket})
	if err != nil {
		return fmt.Errorf("create bucket %s: %w", bucket, err)
	}
	if envelope.Success {
		return nil
	}
	if strings.Contains(strings.ToLower(envelope.errorText()), "already exists") {
		return nil
	}
	return fmt.Errorf("create bucket %s: HTTP %d: %s", bucket, status, envelope.errorText())
}

// noSuchBucketCode is R2's NoSuchBucket.
const noSuchBucketCode = 10006

func (c *Client) deleteBucket(ctx context.Context, bucket string) error {
	envelope, status, err := c.do(ctx, http.MethodDelete,
		fmt.Sprintf("/accounts/%s/r2/buckets/%s", c.cfg.AccountID, bucket), nil)
	if err != nil {
		return fmt.Errorf("delete bucket %s: %w", bucket, err)
	}
	if envelope.Success {
		return nil
	}
	// Only this answer says that the bucket itself is gone. Another 404 may mean
	// the account or the address, and the store would count as emptied.
	for _, answer := range envelope.Errors {
		if answer.Code == noSuchBucketCode {
			return nil
		}
	}
	return fmt.Errorf("delete bucket %s: HTTP %d: %s", bucket, status, envelope.errorText())
}

func (c *Client) resolvePermissionGroups(ctx context.Context) (readID, writeID string, err error) {
	envelope, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/accounts/%s/tokens/permission_groups", c.cfg.AccountID), nil)
	if err != nil {
		return "", "", fmt.Errorf("list permission groups: %w", err)
	}
	if !envelope.Success {
		return "", "", fmt.Errorf("list permission groups: HTTP %d: %s", status, envelope.errorText())
	}
	var groups []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(envelope.Result, &groups); err != nil {
		return "", "", fmt.Errorf("parse permission groups: %w", err)
	}
	for _, group := range groups {
		switch group.Name {
		case permissionGroupItemRead:
			readID = group.ID
		case permissionGroupItemWrite:
			writeID = group.ID
		}
	}
	if readID == "" || writeID == "" {
		return "", "", fmt.Errorf("R2 bucket item permission groups not found (read=%q write=%q)", readID, writeID)
	}
	return readID, writeID, nil
}

func (c *Client) createBucketToken(ctx context.Context, bucket, readID, writeID string) (tokenID, tokenValue string, err error) {
	return c.createScopedToken(ctx, "homelab-backup-"+bucket, c.cfg.Jurisdiction, bucket, []string{readID, writeID}, time.Time{})
}

// createScopedToken mints a token for one bucket. With expires the provider
// itself ends the token at that time.
func (c *Client) createScopedToken(ctx context.Context, name, jurisdiction, bucket string, groupIDs []string, expires time.Time) (tokenID, tokenValue string, err error) {
	// Bucket resource shape per developers.cloudflare.com/r2/api/tokens:
	// com.cloudflare.edge.r2.bucket.<ACCOUNT_ID>_<JURISDICTION>_<BUCKET>.
	resource := fmt.Sprintf("com.cloudflare.edge.r2.bucket.%s_%s_%s", c.cfg.AccountID, jurisdiction, bucket)
	groups := make([]map[string]string, 0, len(groupIDs))
	for _, id := range groupIDs {
		groups = append(groups, map[string]string{"id": id})
	}
	payload := map[string]any{
		"name": name,
		"policies": []map[string]any{{
			"effect":            "allow",
			"resources":         map[string]string{resource: "*"},
			"permission_groups": groups,
		}},
	}
	if !expires.IsZero() {
		payload["expires_on"] = expires.UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	envelope, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/accounts/%s/tokens", c.cfg.AccountID), payload)
	if err != nil {
		return "", "", fmt.Errorf("create bucket token: %w", err)
	}
	if !envelope.Success {
		return "", "", fmt.Errorf("create bucket token: HTTP %d: %s", status, envelope.errorText())
	}
	var result struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return "", "", fmt.Errorf("parse bucket token: %w", err)
	}
	if result.ID == "" || result.Value == "" {
		return "", "", fmt.Errorf("bucket token response missing id or value")
	}
	return result.ID, result.Value, nil
}

func (c *Client) deleteToken(ctx context.Context, tokenID string) error {
	envelope, status, err := c.do(ctx, http.MethodDelete,
		fmt.Sprintf("/accounts/%s/tokens/%s", c.cfg.AccountID, tokenID), nil)
	if err != nil {
		return fmt.Errorf("delete token %s: %w", tokenID, err)
	}
	if envelope.Success || status == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("delete token %s: HTTP %d: %s", tokenID, status, envelope.errorText())
}
