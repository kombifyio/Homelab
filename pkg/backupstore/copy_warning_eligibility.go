package backupstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lib/pq"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/demoguard"
)

const (
	// CopiesWarningNoticeHomeAssistantV1 identifies the personal advance
	// Home Assistant copies warning already acknowledged before a home ends
	// (D-2026-12-29-03, ADR-041).
	CopiesWarningNoticeHomeAssistantV1 = "home-assistant-copies-v1"

	copiesWarningMaxSubjectLen     = 255
	copiesWarningMaxListedItems    = 50
	copiesWarningMaxOperationIDLen = 128
)

// CopiesExpiryReason explains which active retention boundary governs an
// expiring managed copy store.
type CopiesExpiryReason string

const (
	CopiesExpiryPlanEnded    CopiesExpiryReason = "plan_ended"
	CopiesExpiryHomeEnded    CopiesExpiryReason = "home_ended"
	CopiesExpiryFormerStore  CopiesExpiryReason = "former_store_expiring"
	CopiesExpiryStoreRetired CopiesExpiryReason = "store_retiring"
)

// Stable ineligibility reason codes for personal advance-warning delivery
// checks. They name only state boundaries, never credentials or personal data.
const (
	CopiesWarningIneligibleRecipient        = "recipient_not_personal_owner"
	CopiesWarningIneligibleErasure          = "account_erasure_recorded"
	CopiesWarningIneligibleNotExpiring      = "managed_copy_not_expiring"
	CopiesWarningIneligibleBindingMismatch  = "managed_copy_store_changed"
	CopiesWarningIneligibleDeadlineMismatch = "managed_copy_deadline_changed"
	CopiesWarningIneligibleExpired          = "managed_copy_window_expired"
	CopiesWarningIneligibleAlreadyWarned    = "managed_copy_already_warned"
	CopiesWarningIneligibleNotConfirmed     = "managed_copy_end_unconfirmed"
	CopiesWarningIneligibleNoArchive        = "no_qualifying_completed_archive"
)

var copiesWarningInstallationID = regexp.MustCompile(`^home-assistant-[0-9a-f]{32}$`)

// CopiesWarningDeliveryCheck pins a personal advance-warning delivery check to
// one tenant, stack, recipient owner, and managed store custody binding.
type CopiesWarningDeliveryCheck struct {
	TenantID     string
	StackID      string
	OwnerID      string
	StoreBinding string
	// ExpectedEndsAt optionally pins delivery to the exact deadline carried on
	// an enqueued notice. When set, any moved or expired deadline fails closed.
	ExpectedEndsAt time.Time
	// Encryptor opens the store's repository password in memory to derive
	// CopyGenerationBinding (from homeassistant_archive.go). Without it, no
	// qualifying downloadable Home Assistant archive can be proved and
	// delivery fails closed.
	Encryptor *auth.SecretEncryptor
}

// CopiesWarningDeliveryEligibility is the read-only delivery eligibility
// verdict for one expiring managed copy store.
type CopiesWarningDeliveryEligibility struct {
	Eligible               bool
	ReasonCode             string
	TenantID               string
	StackID                string
	OwnerID                string
	StoreBinding           string
	EndsAt                 time.Time
	ExpiryReason           CopiesExpiryReason
	AlreadyWarnedInAdvance bool
	WarnedNotice           string
	WarnedAt               *time.Time
}

// PersonalCopiesWarningRecipient reports whether tenantID and ownerID identify
// a real personal human Auth0 owner ("<provider>|<id>") eligible to receive a
// personal advance warning about expiring managed copies. Matches Cloud's
// personSubject rule (provider|id, <=255 bytes, no whitespace/control chars)
// and rejects machine principals, local breakglass accounts, shared demo
// accounts, and reserved operator tenants.
func PersonalCopiesWarningRecipient(tenantID, ownerID string) bool {
	tenantID = strings.TrimSpace(tenantID)
	ownerID = strings.TrimSpace(ownerID)
	if tenantID == "" || !validPinnedIdentifier(ownerID) {
		return false
	}
	provider, id, ok := strings.Cut(ownerID, "|")
	if !ok || provider == "" || !validPinnedIdentifier(id) {
		return false
	}
	if operatortenant.IsReserved(tenantID) {
		return false
	}
	lowerOwner := strings.ToLower(ownerID)
	if strings.HasSuffix(lowerOwner, "@clients") || strings.HasPrefix(lowerOwner, "breakglass:") {
		return false
	}
	if demoguard.IsDemoSubject(tenantID, ownerID) {
		return false
	}
	return true
}

func validPinnedIdentifier(value string) bool {
	if value == "" || len(value) > copiesWarningMaxSubjectLen {
		return false
	}
	return !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

// ValidCopiesStoreBinding reports whether binding is a canonical 64-character
// lowercase hex SHA-256 managed store custody binding (copyReadBinding).
func ValidCopiesStoreBinding(binding string) bool {
	if len(binding) != 64 {
		return false
	}
	for i := 0; i < len(binding); i++ {
		c := binding[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// CheckPersonalCopiesWarningDelivery verifies inside a tenant-scoped
// transaction whether an expiring managed copy store is currently eligible for
// personal advance-warning delivery. It neither modifies stores nor sends
// notifications.
func (s *PostgresCustodyStore) CheckPersonalCopiesWarningDelivery(ctx context.Context, check CopiesWarningDeliveryCheck, now time.Time) (CopiesWarningDeliveryEligibility, error) {
	if s == nil || s.db == nil {
		return CopiesWarningDeliveryEligibility{}, errors.New("check personal copies warning delivery: database not configured")
	}
	tenantID := strings.TrimSpace(check.TenantID)
	if !PersonalCopiesWarningRecipient(tenantID, check.OwnerID) {
		return CopiesWarningDeliveryEligibility{
			ReasonCode:   CopiesWarningIneligibleRecipient,
			TenantID:     tenantID,
			StackID:      strings.TrimSpace(check.StackID),
			OwnerID:      strings.TrimSpace(check.OwnerID),
			StoreBinding: strings.TrimSpace(check.StoreBinding),
		}, nil
	}
	if check.Encryptor == nil {
		check.Encryptor = s.encryptor
	}
	var verdict CopiesWarningDeliveryEligibility
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var checkErr error
		verdict, checkErr = CheckPersonalCopiesWarningDeliveryTx(ctx, tx, check, now)
		return checkErr
	})
	return verdict, err
}

// EligibleCopiesWarningTargets lists every currently expiring managed store of
// a stack that is eligible for personal advance-warning delivery to ownerID.
// A person's own storage is never included and no notification is sent.
func (s *PostgresCustodyStore) EligibleCopiesWarningTargets(ctx context.Context, tenantID, stackID, ownerID string, now time.Time) ([]CopiesWarningDeliveryEligibility, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("list eligible copies warning targets: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if !PersonalCopiesWarningRecipient(tenantID, ownerID) || strings.TrimSpace(stackID) == "" {
		return nil, nil
	}
	var targets []CopiesWarningDeliveryEligibility
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var listErr error
		targets, listErr = EligibleCopiesWarningTargetsTx(ctx, tx, s.encryptor, tenantID, stackID, ownerID, now)
		return listErr
	})
	return targets, err
}

// CheckPersonalCopiesWarningDeliveryTx evaluates personal advance-warning
// delivery eligibility inside a caller-owned transaction whose app.tenant_id
// matches check.TenantID.
func CheckPersonalCopiesWarningDeliveryTx(ctx context.Context, tx *sql.Tx, check CopiesWarningDeliveryCheck, now time.Time) (CopiesWarningDeliveryEligibility, error) {
	tenantID := strings.TrimSpace(check.TenantID)
	stackID := strings.TrimSpace(check.StackID)
	ownerID := strings.TrimSpace(check.OwnerID)
	storeBinding := strings.TrimSpace(check.StoreBinding)
	base := CopiesWarningDeliveryEligibility{
		TenantID:     tenantID,
		StackID:      stackID,
		OwnerID:      ownerID,
		StoreBinding: storeBinding,
	}
	if tx == nil {
		return base, errors.New("check personal copies warning delivery: transaction is required")
	}
	if !PersonalCopiesWarningRecipient(tenantID, ownerID) {
		base.ReasonCode = CopiesWarningIneligibleRecipient
		return base, nil
	}
	if stackID == "" {
		base.ReasonCode = CopiesWarningIneligibleNotExpiring
		return base, nil
	}
	if !ValidCopiesStoreBinding(storeBinding) {
		base.ReasonCode = CopiesWarningIneligibleBindingMismatch
		return base, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if !check.ExpectedEndsAt.IsZero() && !check.ExpectedEndsAt.UTC().Truncate(time.Second).After(now) {
		base.ReasonCode = CopiesWarningIneligibleExpired
		return base, nil
	}
	erased, err := stackHasRecordedCopyErasureTx(ctx, tx, tenantID, stackID)
	if err != nil {
		return base, err
	}
	if erased {
		base.ReasonCode = CopiesWarningIneligibleErasure
		return base, nil
	}
	rows, err := queryCopiesWarningStoreRowsTx(ctx, tx, check.Encryptor, tenantID, stackID, ownerID)
	if err != nil {
		return base, err
	}
	validStoreSeen := false
	for _, row := range rows {
		validStoreSeen = true
		if row.storeBinding == storeBinding {
			verdict := evaluateCopiesWarningStoreRow(tenantID, stackID, ownerID, row, check.ExpectedEndsAt, now)
			if !verdict.Eligible {
				return verdict, nil
			}
			entries, err := loadHostedCopyEntriesForStackTx(ctx, tx, tenantID, stackID, ownerID)
			if err != nil {
				return base, err
			}
			hasArchive, err := storeHasDownloadableArchiveTx(ctx, tx, tenantID, stackID, ownerID, row, entries)
			if err != nil {
				return base, err
			}
			if !hasArchive {
				verdict.Eligible = false
				verdict.ReasonCode = CopiesWarningIneligibleNoArchive
			}
			return verdict, nil
		}
	}
	if validStoreSeen {
		base.ReasonCode = CopiesWarningIneligibleBindingMismatch
	} else {
		base.ReasonCode = CopiesWarningIneligibleNotExpiring
	}
	return base, nil
}

// EligibleCopiesWarningTargetsTx returns every currently expiring managed store
// of stackID that is eligible for personal advance-warning delivery to ownerID
// inside a caller-owned transaction whose app.tenant_id matches tenantID.
// Without an encryptor or a durably confirmed, downloadable Home Assistant
// archive matching the exact CopyGenerationBinding, it fails closed and
// returns no targets.
func EligibleCopiesWarningTargetsTx(ctx context.Context, tx *sql.Tx, encryptor *auth.SecretEncryptor, tenantID, stackID, ownerID string, now time.Time) ([]CopiesWarningDeliveryEligibility, error) {
	tenantID = strings.TrimSpace(tenantID)
	stackID = strings.TrimSpace(stackID)
	ownerID = strings.TrimSpace(ownerID)
	if tx == nil {
		return nil, errors.New("list eligible copies warning targets: transaction is required")
	}
	if encryptor == nil || !PersonalCopiesWarningRecipient(tenantID, ownerID) || stackID == "" {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	erased, err := stackHasRecordedCopyErasureTx(ctx, tx, tenantID, stackID)
	if err != nil {
		return nil, err
	}
	if erased {
		return nil, nil
	}
	rows, err := queryCopiesWarningStoreRowsTx(ctx, tx, encryptor, tenantID, stackID, ownerID)
	if err != nil {
		return nil, err
	}
	var entries []hostedCopyEntryGroup
	entriesLoaded := false
	var eligible []CopiesWarningDeliveryEligibility
	for _, row := range rows {
		verdict := evaluateCopiesWarningStoreRow(tenantID, stackID, ownerID, row, time.Time{}, now)
		if !verdict.Eligible {
			continue
		}
		if !entriesLoaded {
			entries, err = loadHostedCopyEntriesForStackTx(ctx, tx, tenantID, stackID, ownerID)
			if err != nil {
				return nil, err
			}
			entriesLoaded = true
		}
		hasArchive, err := storeHasDownloadableArchiveTx(ctx, tx, tenantID, stackID, ownerID, row, entries)
		if err != nil {
			return nil, err
		}
		if hasArchive {
			eligible = append(eligible, verdict)
		}
	}
	return eligible, nil
}

func stackHasRecordedCopyErasureTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) (bool, error) {
	var erased bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM stack_backup_stores
			WHERE tenant_id = $1 AND stack_id = $2 AND copies_erasure_request <> ''
		) OR EXISTS (
			SELECT 1 FROM stack_home_restores
			WHERE tenant_id = $1 AND stack_id = $2 AND copies_erasure_request <> ''
		)`, tenantID, stackID).Scan(&erased)
	if err != nil {
		return false, fmt.Errorf("check recorded account erasure on backup stores: %w", err)
	}
	return erased, nil
}

type copiesWarningStoreRow struct {
	targetDigest      string
	storeGeneration   string
	storeBinding      string
	isMain            bool
	usable            bool
	available         bool
	wipeAfter         sql.NullTime
	copiesHomeBinding string
	copiesHomeEndedAt sql.NullTime
	copiesHomeNotice  string
	copiesHomeWarned  sql.NullTime
	deletedAt         sql.NullTime
	planEnded         bool
	planKeptUntil     sql.NullTime
	endsAt            sql.NullTime
	homeBindingValid  bool
	dbNow             time.Time
}

func queryCopiesWarningStoreRowsTx(ctx context.Context, tx *sql.Tx, encryptor *auth.SecretEncryptor, tenantID, stackID, ownerID string) ([]copiesWarningStoreRow, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH clk AS MATERIALIZED (
			SELECT clock_timestamp() AS db_now
		)
		SELECT
			f.bucket,
			f.endpoint,
			`+copyReadBinding+` AS store_binding,
			f.is_main,
			f.usable,
			`+copyStoreAvailablePredicate("clk.db_now")+` AS available,
			f.store_generation_num,
			f.former_store_ref,
			f.password_enc,
			f.wipe_after,
			f.copies_home_binding,
			f.copies_home_ended_at,
			f.copies_home_notice,
			f.copies_home_warned_at,
			s.deleted_at,
			plan.stack_id IS NOT NULL AS plan_ended,
			plan.kept_until,
			period.ends_at,
			CASE WHEN f.copies_home_binding = '' OR f.wipe_after IS NULL THEN false
				ELSE f.copies_home_binding = `+copyStoreHomeBindingMatch+`
			END AS home_binding_valid,
			clk.db_now
		`+copyStoreRowsFrom+`
		CROSS JOIN clk
		WHERE s.tenant_id = $1 AND s.id = $2 AND s.owner_subject_id = $3
			AND s.owner_subject_id <> '' AND f.copies_erasure_request = ''
		ORDER BY f.is_main DESC, f.bucket, store_binding`,
		tenantID, stackID, ownerID)
	if err != nil {
		return nil, fmt.Errorf("read managed backup stores for personal warning eligibility: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []copiesWarningStoreRow
	genCounts := map[string]int{}
	for rows.Next() {
		var row copiesWarningStoreRow
		var bucket, endpoint, formerRef, passwordEnc string
		var genNum int
		if err := rows.Scan(
			&bucket,
			&endpoint,
			&row.storeBinding,
			&row.isMain,
			&row.usable,
			&row.available,
			&genNum,
			&formerRef,
			&passwordEnc,
			&row.wipeAfter,
			&row.copiesHomeBinding,
			&row.copiesHomeEndedAt,
			&row.copiesHomeNotice,
			&row.copiesHomeWarned,
			&row.deletedAt,
			&row.planEnded,
			&row.planKeptUntil,
			&row.endsAt,
			&row.homeBindingValid,
			&row.dbNow,
		); err != nil {
			return nil, fmt.Errorf("scan managed backup store warning eligibility: %w", err)
		}
		targetDigest, _, generation, ok := resolveCopyStoreIdentity(ctx, encryptor, tenantID, stackID, ownerID, bucket, endpoint, row.isMain, genNum, formerRef, passwordEnc)
		if !ok {
			continue
		}
		row.targetDigest, row.storeGeneration = targetDigest, generation
		if row.storeGeneration != "" && row.available {
			genCounts[row.storeGeneration]++
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Fail closed on duplicate store generations across currently available
	// rows of the same home (matching CopyTargetsByGeneration in retained_read.go)
	// without letting already-expired or invalid former rows mask a live store.
	for i := range out {
		if out[i].storeGeneration != "" && genCounts[out[i].storeGeneration] != 1 {
			out[i].storeGeneration = ""
		}
	}
	return out, nil
}

func copiesWarningOperationName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "kombify-migration-" + hex.EncodeToString(sum[:])
}

func copiesWarningEncoded(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return copiesWarningOperationName(string(raw))
}

func copiesWarningEntryOwnerPrefix(tenantID, ownerID string) string {
	return "instance-copy-entries/" + copiesWarningEncoded(tenantID, ownerID) + "/"
}

func copiesWarningEntryKey(tenantID, ownerID, stackID, bindingRef, installation, generation string) string {
	return copiesWarningEntryOwnerPrefix(tenantID, ownerID) + copiesWarningEncoded(tenantID, ownerID, stackID, bindingRef, installation, generation)
}

func copiesWarningCopyPrefix(tenantID, stackID, ownerID, bindingRef string) string {
	return "instance-copies/" + copiesWarningEncoded(tenantID, stackID, ownerID, bindingRef, "") + "/"
}

func copiesWarningBackupKey(tenantID, stackID, ownerID, bindingRef, operationID string) string {
	return "instance-backup/" + copiesWarningEncoded(tenantID, stackID, ownerID, bindingRef, operationID)
}

type hostedCopyEntryGroup struct {
	bindingRef   string
	installation string
	copyPrefix   string
	generations  map[string]string
	invalid      bool
}

// loadHostedCopyEntriesForStackTx reads durably confirmed server-side copy
// entry records written in home_assistant_operations (hosted copy binding 33).
// Any malformed or conflicting entry under a binding_ref marks that binding
// ambiguous so it never qualifies a warning.
func loadHostedCopyEntriesForStackTx(ctx context.Context, tx *sql.Tx, tenantID, stackID, ownerID string) ([]hostedCopyEntryGroup, error) {
	ownerPrefix := copiesWarningEntryOwnerPrefix(tenantID, ownerID)
	ownerHash := copiesWarningEncoded(tenantID, ownerID)
	rows, err := tx.QueryContext(ctx, `
		SELECT operation_key, receipt
		FROM home_assistant_operations
		WHERE tenant_id = $1
			AND starts_with(operation_key, $2)
			AND receipt->'complete' = 'true'::jsonb
			AND (receipt->>'stack_id' = $3 OR COALESCE(receipt->>'stack_id', '') = '')
		ORDER BY operation_key`,
		tenantID, ownerPrefix, stackID)
	if err != nil {
		return nil, fmt.Errorf("read hosted Home Assistant copy entries for warning eligibility: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byBinding := map[string]*hostedCopyEntryGroup{}
	for rows.Next() {
		var opKey string
		var raw []byte
		if err := rows.Scan(&opKey, &raw); err != nil {
			return nil, fmt.Errorf("scan hosted Home Assistant copy entry: %w", err)
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m["complete"] != true {
			continue
		}
		recStack, _ := m["stack_id"].(string)
		bindingRef, _ := m["binding_ref"].(string)
		if bindingRef == "" {
			continue
		}
		if recStack != stackID {
			// Match HostedCopyReader.Resolve: an invalid complete entry with an
			// empty stack_id under this binding_ref makes that binding
			// ambiguous and prevents downloads for this owner.
			if recStack == "" {
				group := byBinding[bindingRef]
				if group == nil {
					group = &hostedCopyEntryGroup{
						bindingRef:  bindingRef,
						copyPrefix:  copiesWarningCopyPrefix(tenantID, stackID, ownerID, bindingRef),
						generations: map[string]string{},
					}
					byBinding[bindingRef] = group
				}
				group.invalid = true
			}
			continue
		}
		group := byBinding[bindingRef]
		if group == nil {
			group = &hostedCopyEntryGroup{
				bindingRef:  bindingRef,
				copyPrefix:  copiesWarningCopyPrefix(tenantID, stackID, ownerID, bindingRef),
				generations: map[string]string{},
			}
			byBinding[bindingRef] = group
		}
		recTenant, _ := m["tenant_id"].(string)
		recOwnerHash, _ := m["owner_hash"].(string)
		recStore, _ := m["store"].(string)
		installation, _ := m["installation"].(string)
		target, _ := m["archive_target"].(string)
		generation, _ := m["store_generation"].(string)
		copyPrefix, _ := m["copy_prefix"].(string)
		valid := recTenant == tenantID &&
			recOwnerHash == ownerHash &&
			recStore == "stack" &&
			copiesWarningInstallationID.MatchString(installation) &&
			ValidCopiesStoreBinding(target) &&
			ValidCopiesStoreBinding(generation) &&
			copyPrefix == group.copyPrefix &&
			opKey == copiesWarningEntryKey(tenantID, ownerID, stackID, bindingRef, installation, generation)
		if !valid {
			group.invalid = true
			continue
		}
		if group.installation == "" {
			group.installation = installation
		} else if group.installation != installation {
			group.invalid = true
			continue
		}
		if existing, ok := group.generations[generation]; ok && existing != target {
			group.invalid = true
			continue
		}
		group.generations[generation] = target
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	bindingRefs := make([]string, 0, len(byBinding))
	for ref := range byBinding {
		bindingRefs = append(bindingRefs, ref)
	}
	slices.Sort(bindingRefs)
	out := make([]hostedCopyEntryGroup, 0, len(bindingRefs))
	for _, ref := range bindingRefs {
		g := byBinding[ref]
		if g.invalid || g.installation == "" || len(g.generations) == 0 {
			continue
		}
		out = append(out, *g)
	}
	return out, nil
}

type copyListCandidate struct {
	operationKey string
	operationID  string
	sha256       string
	sizeRaw      string
	sizeBytes    int64
}

// storeHasDownloadableArchiveTx verifies that row is currently downloadable
// (current usable store or retained store, matching retained_read.go) and that
// at least one unambiguous hosted copy entry has both a valid listed copy item
// (instance-copies/*) and its matching complete immutable backup receipt
// (instance-backup/*) with the exact receipt JSON keys HostedCopyBinding.CopyDownload
// and SignRetainedArchive require (complete, installation, store_generation,
// archive_target, archive_ref == archiveObjectKey(backupKey), archive_sha256,
// archive_bytes, non-empty archive_etag).
func storeHasDownloadableArchiveTx(ctx context.Context, tx *sql.Tx, tenantID, stackID, ownerID string, row copiesWarningStoreRow, entries []hostedCopyEntryGroup) (bool, error) {
	// Match retained_read.go: a live home whose current store token is revoked
	// without a retirement deadline has neither current nor retained download
	// access until a new token is issued.
	downloadable := (!row.isMain || row.wipeAfter.Valid) || (!row.deletedAt.Valid && row.usable)
	if !downloadable || !ValidCopiesStoreBinding(row.storeGeneration) || !ValidCopiesStoreBinding(row.targetDigest) || len(entries) == 0 {
		return false, nil
	}
	for _, entry := range entries {
		if entry.generations[row.storeGeneration] != row.targetDigest {
			continue
		}
		candidates, err := loadCopyListCandidatesTx(ctx, tx, tenantID, entry, row.storeGeneration, row.targetDigest)
		if err != nil {
			return false, err
		}
		backupKeys := make([]string, 0, len(candidates))
		expectedRefs := make([]string, 0, len(candidates))
		sha256s := make([]string, 0, len(candidates))
		sizeRaws := make([]string, 0, len(candidates))
		for _, item := range candidates {
			backupKey := copiesWarningBackupKey(tenantID, stackID, ownerID, entry.bindingRef, item.operationID)
			expectedRef := archiveObjectKey(backupKey)
			if err := (ArchiveReceipt{ObjectKey: expectedRef, SHA256: item.sha256, Bytes: item.sizeBytes}).valid(); err != nil {
				continue
			}
			backupKeys = append(backupKeys, backupKey)
			expectedRefs = append(expectedRefs, expectedRef)
			sha256s = append(sha256s, item.sha256)
			sizeRaws = append(sizeRaws, item.sizeRaw)
		}
		if len(backupKeys) == 0 {
			continue
		}
		var exists bool
		err = tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM unnest($2::text[], $3::text[], $4::text[], $5::text[])
					AS c(operation_key, archive_ref, archive_sha256, archive_bytes)
				JOIN home_assistant_operations b
					ON b.tenant_id = $1
					AND b.operation_key = c.operation_key
				WHERE b.receipt->'complete' = 'true'::jsonb
					AND b.receipt->>'installation' = $6
					AND b.receipt->>'store_generation' = $7
					AND b.receipt->>'archive_target' = $8
					AND b.receipt->>'archive_ref' = c.archive_ref
					AND b.receipt->>'archive_sha256' = c.archive_sha256
					AND jsonb_typeof(b.receipt->'archive_bytes') = 'number'
					AND (b.receipt->>'archive_bytes') = c.archive_bytes
					AND COALESCE(b.receipt->>'archive_etag', '') <> ''
			)`,
			tenantID, pq.Array(backupKeys), pq.Array(expectedRefs), pq.Array(sha256s), pq.Array(sizeRaws),
			entry.installation, row.storeGeneration, row.targetDigest).Scan(&exists)
		if err != nil {
			return false, fmt.Errorf("check downloadable Home Assistant backup receipt: %w", err)
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

func loadCopyListCandidatesTx(ctx context.Context, tx *sql.Tx, tenantID string, entry hostedCopyEntryGroup, storeGeneration, targetDigest string) ([]copyListCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT item.operation_key,
			COALESCE(item.receipt->>'backup_operation_id', ''),
			COALESCE(item.receipt->>'sha256', ''),
			COALESCE(item.receipt->>'size_bytes', '')
		FROM home_assistant_operations item
		WHERE item.tenant_id = $1
			AND starts_with(item.operation_key, $2)
			AND item.receipt->'complete' = 'true'::jsonb
			AND item.receipt->>'store_generation' = $3
			AND item.receipt->>'archive_target' = $4
			AND item.receipt->>'installation' = $5
			AND COALESCE(item.receipt->>'backup_operation_id', '') <> ''
			AND COALESCE(item.receipt->>'sha256', '') ~ '^[0-9a-f]{64}$'
			AND jsonb_typeof(item.receipt->'size_bytes') = 'number'
			AND (item.receipt->>'size_bytes') ~ '^[1-9][0-9]*$'
		ORDER BY item.created_at DESC, item.operation_key
		LIMIT $6`,
		tenantID, entry.copyPrefix, storeGeneration, targetDigest, entry.installation, copiesWarningMaxListedItems)
	if err != nil {
		return nil, fmt.Errorf("read completed Home Assistant copy items for warning eligibility: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []copyListCandidate
	for rows.Next() {
		var c copyListCandidate
		if err := rows.Scan(&c.operationKey, &c.operationID, &c.sha256, &c.sizeRaw); err != nil {
			return nil, fmt.Errorf("scan completed Home Assistant copy item: %w", err)
		}
		if c.operationID == "" || len(c.operationID) > copiesWarningMaxOperationIDLen {
			continue
		}
		if c.operationKey != entry.copyPrefix+copiesWarningOperationName(c.operationID) {
			continue
		}
		size, parseErr := strconv.ParseInt(c.sizeRaw, 10, 64)
		if parseErr != nil || size <= 0 {
			continue
		}
		c.sizeBytes = size
		out = append(out, c)
	}
	return out, rows.Err()
}

func evaluateCopiesWarningStoreRow(tenantID, stackID, ownerID string, row copiesWarningStoreRow, expectedEndsAt, now time.Time) CopiesWarningDeliveryEligibility {
	verdict := CopiesWarningDeliveryEligibility{
		TenantID:     tenantID,
		StackID:      stackID,
		OwnerID:      ownerID,
		StoreBinding: row.storeBinding,
	}
	if row.deletedAt.Valid && !row.wipeAfter.Valid {
		verdict.ReasonCode = CopiesWarningIneligibleNotExpiring
		return verdict
	}
	if row.planEnded && !row.planKeptUntil.Valid {
		verdict.ReasonCode = CopiesWarningIneligibleNotExpiring
		return verdict
	}
	if row.copiesHomeBinding != "" && (!row.homeBindingValid || !sameNullTime(row.copiesHomeEndedAt, row.deletedAt)) {
		verdict.ReasonCode = CopiesWarningIneligibleBindingMismatch
		return verdict
	}
	if !row.endsAt.Valid {
		if row.copiesHomeBinding != "" {
			verdict.ReasonCode = CopiesWarningIneligibleNotConfirmed
		} else {
			verdict.ReasonCode = CopiesWarningIneligibleNotExpiring
		}
		return verdict
	}

	endsAt := row.endsAt.Time.UTC()
	var reason CopiesExpiryReason
	switch {
	case row.planEnded && row.planKeptUntil.Valid && !endsAt.Before(row.planKeptUntil.Time.UTC()):
		reason = CopiesExpiryPlanEnded
	case row.copiesHomeBinding != "" && row.copiesHomeEndedAt.Valid:
		reason = CopiesExpiryHomeEnded
	case !row.isMain:
		reason = CopiesExpiryFormerStore
	default:
		reason = CopiesExpiryStoreRetired
	}
	verdict.EndsAt = endsAt
	verdict.ExpiryReason = reason

	effectiveNow := now.UTC()
	if row.dbNow.UTC().After(effectiveNow) {
		effectiveNow = row.dbNow.UTC()
	}
	// Match true download signing (ExportSigner.presignDownload and
	// Client.issueReadAccess): both truncate the deadline to whole seconds and
	// return ErrNotRetained once endsAt.Truncate(time.Second) <= now.
	if !endsAt.Truncate(time.Second).After(effectiveNow) {
		verdict.ReasonCode = CopiesWarningIneligibleExpired
		return verdict
	}
	if !expectedEndsAt.IsZero() && !endsAt.UTC().Equal(expectedEndsAt.UTC()) {
		verdict.ReasonCode = CopiesWarningIneligibleDeadlineMismatch
		return verdict
	}

	// If the owner already personally acknowledged the advance warning before
	// this exact confirmed home end and no earlier plan deadline shortened the
	// 30-day window, no duplicate advance warning is eligible for that end.
	if reason == CopiesExpiryHomeEnded &&
		row.copiesHomeNotice == CopiesWarningNoticeHomeAssistantV1 &&
		row.copiesHomeWarned.Valid &&
		row.copiesHomeEndedAt.Valid &&
		row.copiesHomeWarned.Time.UTC().Before(row.copiesHomeEndedAt.Time.UTC()) {
		warnedAt := row.copiesHomeWarned.Time.UTC()
		verdict.AlreadyWarnedInAdvance = true
		verdict.WarnedNotice = row.copiesHomeNotice
		verdict.WarnedAt = &warnedAt
		verdict.ReasonCode = CopiesWarningIneligibleAlreadyWarned
		return verdict
	}

	verdict.Eligible = true
	return verdict
}

func sameNullTime(a, b sql.NullTime) bool {
	if a.Valid != b.Valid {
		return false
	}
	if !a.Valid {
		return true
	}
	return a.Time.UTC().Equal(b.Time.UTC())
}
