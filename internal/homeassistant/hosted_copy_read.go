package homeassistant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

var (
	// ErrCopyBindingNotFound says no durably confirmed server-side copy entry
	// exists for this tenant, owner, binding and home.
	ErrCopyBindingNotFound = errors.New("no confirmed copy binding exists")
	// ErrAmbiguousCopyBinding refuses a copy resolution when more than one home,
	// installation or conflicting store reference matches.
	ErrAmbiguousCopyBinding = errors.New("confirmed copy binding is ambiguous")

	copyDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func validCopyDigest(value string) bool {
	return copyDigestPattern.MatchString(value)
}

func copyEntryOwnerPrefix(tenant, owner string) string {
	return "instance-copy-entries/" + encoded(tenant, owner) + "/"
}

func copyEntryKey(tenant, owner, stack, bindingRef, installation, generation string) string {
	return copyEntryOwnerPrefix(tenant, owner) + encoded(tenant, owner, stack, bindingRef, installation, generation)
}

func copyPrefixFor(tenant, stack, owner, bindingRef string) string {
	return "instance-copies/" + encoded(tenant, stack, owner, bindingRef, "") + "/"
}

func backupKeyFor(tenant, stack, owner, bindingRef, operationID string) string {
	return "instance-backup/" + encoded(tenant, stack, owner, bindingRef, operationID)
}

// rememberCopyEntry durably records the immutable reference for a completed
// managed-store copy once tenant, owner, home, binding, live-proved
// installation and store generation are all confirmed. Pre-existing receipts
// without full provenance are left alone; nothing is inferred.
func (b *InstanceBinding) rememberCopyEntry(ctx context.Context, target, installation, generation string) error {
	if b == nil || b.Recovery == nil || b.Custody == nil {
		return nil
	}
	source, kept := b.Archives.(stackSource)
	if !kept || b.Recovery.Store != "stack" {
		return nil
	}
	tenant, stack, owner, bindingRef := b.Recovery.Entry[0], b.Recovery.Entry[1], b.Recovery.Entry[2], b.Recovery.Entry[3]
	if tenant == "" || stack == "" || owner == "" || bindingRef == "" ||
		tenant != source.tenant || stack != source.stack || bindingRef != b.BindingRef ||
		len(b.Entry) != 4 || b.Entry[0] != tenant || b.Entry[1] != stack || b.Entry[2] != owner || b.Entry[3] != bindingRef {
		return nil
	}
	if !installationID.MatchString(installation) || !validCopyDigest(target) || !validCopyDigest(generation) {
		return nil
	}
	key := copyEntryKey(tenant, owner, stack, bindingRef, installation, generation)
	if _, existing, err := b.Custody.Claim(ctx, key); err != nil {
		return err
	} else if existing["complete"] == true {
		return nil
	}
	record := map[string]any{
		"tenant_id":           tenant,
		"stack_id":            stack,
		"owner_hash":          encoded(tenant, owner),
		"binding_ref":         bindingRef,
		copyInstallationField: installation,
		"store":               "stack",
		"archive_target":      target,
		copyGenerationField:   generation,
		"copy_prefix":         copyPrefixFor(tenant, stack, owner, bindingRef),
		"complete":            true,
	}
	if err := b.Custody.Save(ctx, key, record); errors.Is(err, errReceiptComplete) {
		return nil
	} else {
		return err
	}
}

// HostedCopyReader resolves read-only personal copy listings and downloads from
// durably confirmed backup references in Postgres without any local enrollment
// file or local Home Assistant control capability.
type HostedCopyReader struct {
	db      *sql.DB
	custody *backupstore.PostgresCustodyStore
}

// NewHostedCopyReader constructs a read-only server-side reader for confirmed
// personal Home Assistant copies in managed stores.
func NewHostedCopyReader(db *sql.DB, encryptor *auth.SecretEncryptor) (*HostedCopyReader, error) {
	if db == nil {
		return nil, errors.New("home Assistant hosted copy reader requires database")
	}
	custody, err := backupstore.NewPostgresCustodyStore(db, encryptor)
	if err != nil {
		return nil, err
	}
	return &HostedCopyReader{db: db, custody: custody}, nil
}

func (r *HostedCopyReader) tenantTx(ctx context.Context, tenant string) (*sql.Tx, error) {
	if r == nil || r.db == nil || r.custody == nil || tenant == "" {
		return nil, ErrUnauthorized
	}
	tx, err := tenantcontext.Database(ctx, r.db).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, tenant); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

type copyEntryRecord struct {
	StackID      string
	BindingRef   string
	Installation string
	Target       string
	Generation   string
}

func parseCopyEntryRecord(tenant, owner, opKey string, raw []byte) (rec copyEntryRecord, complete, valid bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return copyEntryRecord{}, true, false
	}
	if m["complete"] != true {
		return copyEntryRecord{}, false, false
	}
	rec.StackID = str(m, "stack_id")
	rec.BindingRef = str(m, "binding_ref")
	rec.Installation = str(m, copyInstallationField)
	rec.Target = str(m, "archive_target")
	rec.Generation = str(m, copyGenerationField)
	if str(m, "tenant_id") != tenant ||
		str(m, "owner_hash") != encoded(tenant, owner) ||
		rec.StackID == "" || rec.BindingRef == "" ||
		str(m, "store") != "stack" ||
		!installationID.MatchString(rec.Installation) ||
		!validCopyDigest(rec.Target) ||
		!validCopyDigest(rec.Generation) ||
		str(m, "copy_prefix") != copyPrefixFor(tenant, rec.StackID, owner, rec.BindingRef) ||
		opKey != copyEntryKey(tenant, owner, rec.StackID, rec.BindingRef, rec.Installation, rec.Generation) {
		return rec, true, false
	}
	return rec, true, true
}

// RetainedCopies lists the person's removed homes that hold durably confirmed
// personal copies in retained managed stores whose exact recorded generation is
// still unambiguously available. Ambiguous or unconfirmed entries are excluded.
func (r *HostedCopyReader) RetainedCopies(ctx context.Context, tenant, owner string) ([]RetainedCopies, error) {
	if r == nil || r.db == nil || r.custody == nil || tenant == "" || owner == "" {
		return []RetainedCopies{}, nil
	}
	tx, err := r.tenantTx(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT operation_key, receipt FROM home_assistant_operations WHERE tenant_id=$1 AND starts_with(operation_key,$2) ORDER BY operation_key`,
		tenant, copyEntryOwnerPrefix(tenant, owner))
	if err != nil {
		return nil, err
	}
	type entryGroup struct {
		installation string
		generations  map[string]string
		invalid      bool
	}
	groups := map[[2]string]*entryGroup{}
	for rows.Next() {
		var opKey string
		var raw []byte
		if err = rows.Scan(&opKey, &raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rec, complete, valid := parseCopyEntryRecord(tenant, owner, opKey, raw)
		if !complete {
			continue
		}
		if rec.StackID == "" || rec.BindingRef == "" {
			continue
		}
		id := [2]string{rec.StackID, rec.BindingRef}
		g := groups[id]
		if g == nil {
			g = &entryGroup{generations: map[string]string{}}
			groups[id] = g
		}
		if !valid {
			g.invalid = true
			continue
		}
		if g.installation == "" {
			g.installation = rec.Installation
		} else if g.installation != rec.Installation {
			g.invalid = true
			continue
		}
		if existing, ok := g.generations[rec.Generation]; ok && existing != rec.Target {
			g.invalid = true
			continue
		}
		g.generations[rec.Generation] = rec.Target
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	keys := make([][2]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		if a[0] < b[0] {
			return -1
		}
		if a[0] > b[0] {
			return 1
		}
		if a[1] < b[1] {
			return -1
		}
		if a[1] > b[1] {
			return 1
		}
		return 0
	})

	out := []RetainedCopies{}
	now := time.Now()
	for _, id := range keys {
		g := groups[id]
		if g.invalid || g.installation == "" || len(g.generations) == 0 {
			continue
		}
		until, err := r.custody.RetainedUntilForGenerations(ctx, tx, tenant, id[0], owner, g.generations)
		if err != nil {
			return nil, err
		}
		if until.IsZero() || !now.Before(until) {
			continue
		}
		item := RetainedCopies{StackID: id[0], BindingRef: id[1], CopiesUntil: until.UTC()}
		err = tx.QueryRowContext(ctx,
			`SELECT name FROM stacks WHERE tenant_id=$1 AND id=$2 AND owner_subject_id=$3 AND deleted_at IS NOT NULL`,
			tenant, id[0], owner).Scan(&item.StackName)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// HostedCopyBinding is one strictly verified, read-only server-side resolution
// of a person's own Home Assistant copies. It carries no Home Assistant client,
// token, emergency key or mutation authority.
type HostedCopyBinding struct {
	TenantID     string
	StackID      string
	OwnerID      string
	BindingRef   string
	Installation string
	Generations  map[string]string
	Ended        bool

	db      *sql.DB
	custody *backupstore.PostgresCustodyStore
}

// Resolve selects the exact confirmed server-side copy entry for (tenant,
// owner, bindingRef) and optional stackID. Missing, conflicting or ambiguous
// entries fail closed.
func (r *HostedCopyReader) Resolve(ctx context.Context, tenant, owner, bindingRef, stackID string) (*HostedCopyBinding, error) {
	if r == nil || r.db == nil || r.custody == nil || tenant == "" || owner == "" || bindingRef == "" {
		return nil, ErrUnauthorized
	}
	tx, err := r.tenantTx(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT operation_key, receipt FROM home_assistant_operations WHERE tenant_id=$1 AND starts_with(operation_key,$2) AND receipt->>'binding_ref'=$3 ORDER BY operation_key`,
		tenant, copyEntryOwnerPrefix(tenant, owner), bindingRef)
	if err != nil {
		return nil, err
	}
	var matchedStack, matchedInstallation string
	generations := map[string]string{}
	for rows.Next() {
		var opKey string
		var raw []byte
		if err = rows.Scan(&opKey, &raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rec, complete, valid := parseCopyEntryRecord(tenant, owner, opKey, raw)
		if !complete {
			continue
		}
		if !valid {
			if stackID == "" || rec.StackID == "" || rec.StackID == stackID {
				_ = rows.Close()
				return nil, ErrAmbiguousCopyBinding
			}
			continue
		}
		if stackID != "" && rec.StackID != stackID {
			continue
		}
		if matchedStack == "" {
			matchedStack = rec.StackID
		} else if matchedStack != rec.StackID {
			_ = rows.Close()
			return nil, ErrAmbiguousCopyBinding
		}
		if matchedInstallation == "" {
			matchedInstallation = rec.Installation
		} else if matchedInstallation != rec.Installation {
			_ = rows.Close()
			return nil, ErrAmbiguousCopyBinding
		}
		if existing, ok := generations[rec.Generation]; ok && existing != rec.Target {
			_ = rows.Close()
			return nil, ErrAmbiguousCopyBinding
		}
		generations[rec.Generation] = rec.Target
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if matchedStack == "" || matchedInstallation == "" || len(generations) == 0 {
		return nil, ErrCopyBindingNotFound
	}
	var ended bool
	err = tx.QueryRowContext(ctx,
		`SELECT deleted_at IS NOT NULL FROM stacks WHERE tenant_id=$1 AND id=$2 AND owner_subject_id=$3`,
		tenant, matchedStack, owner).Scan(&ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	return &HostedCopyBinding{
		TenantID:     tenant,
		StackID:      matchedStack,
		OwnerID:      owner,
		BindingRef:   bindingRef,
		Installation: matchedInstallation,
		Generations:  generations,
		Ended:        ended,
		db:           r.db,
		custody:      r.custody,
	}, nil
}

func (b *HostedCopyBinding) valid() bool {
	return b != nil && b.db != nil && b.custody != nil &&
		b.TenantID != "" && b.StackID != "" && b.OwnerID != "" && b.BindingRef != "" &&
		installationID.MatchString(b.Installation) && len(b.Generations) > 0
}

func (b *HostedCopyBinding) tenantTx(ctx context.Context) (*sql.Tx, error) {
	if !b.valid() {
		return nil, ErrUnauthorized
	}
	tx, err := tenantcontext.Database(ctx, b.db).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, b.TenantID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// OwnCopies lists one page of the completed copies that match this entry's exact
// confirmed tenant, owner, home, installation and unambiguous available store
// generation. The offer names the person, the entry, the installation and every
// readable store generation, so a cursor ends with any change of them.
func (b *HostedCopyBinding) OwnCopies(ctx context.Context, provider backupstore.ReadAccessProvider, cursor string) (OwnCopies, error) {
	if !b.valid() {
		return OwnCopies{}, ErrUnauthorized
	}
	out := OwnCopies{Store: "stack", Copies: []OwnCopy{}}
	var currentTarget, currentGeneration string
	if !b.Ended {
		store, _, err := b.custody.OpenHomeAssistantArchive(ctx, b.TenantID, b.StackID)
		if err != nil && !errors.Is(err, backupstore.ErrCustodyNotFound) {
			return OwnCopies{}, err
		}
		if err == nil && store != nil {
			currentTarget = store.Target()
			currentGeneration = store.GenerationBinding(b.OwnerID)
		}
	}
	targets, err := b.custody.CopyTargetsByGeneration(ctx, b.TenantID, b.StackID, b.OwnerID, currentTarget, currentGeneration, provider != nil)
	if err != nil {
		return OwnCopies{}, err
	}
	// Only generations this entry recorded with exactly that store count.
	var generations, archiveTargets []string
	for _, generation := range slices.Sorted(maps.Keys(targets)) {
		if target, recorded := b.Generations[generation]; recorded && target == targets[generation].Target {
			generations, archiveTargets = append(generations, generation), append(archiveTargets, target)
		}
	}
	prefix := copyPrefixFor(b.TenantID, b.StackID, b.OwnerID, b.BindingRef)
	out.Offer = operationName(prefix + "\x00" + b.Installation + "\x00" + strings.Join(generations, "\x00"))
	after, err := copiesAfter(out.Offer, cursor)
	if err != nil {
		return OwnCopies{}, err
	}
	if len(generations) == 0 {
		return out, nil
	}

	tx, err := b.tenantTx(ctx)
	if err != nil {
		return OwnCopies{}, err
	}
	defer tx.Rollback()

	// Filtered before the limit, like Journal.ListCopies: neither an abandoned
	// claim nor a copy of another installation or store takes a place on the page.
	rows, err := tx.QueryContext(ctx, `
		SELECT item.operation_key, item.receipt
		FROM home_assistant_operations item
		JOIN unnest($4::text[], $5::text[]) AS allowed(generation, target)
		  ON item.receipt->>'store_generation' = allowed.generation AND item.receipt->>'archive_target' = allowed.target
		LEFT JOIN home_assistant_operations anchor
		  ON anchor.tenant_id = item.tenant_id AND anchor.operation_key = $2 || $3
		    AND anchor.receipt->'complete' = 'true'::jsonb
		WHERE item.tenant_id = $1 AND starts_with(item.operation_key, $2)
		  AND item.receipt->'complete' = 'true'::jsonb
		  AND item.receipt->>'installation' = $6
		  AND ($3 = '' OR item.created_at < anchor.created_at
		    OR (item.created_at = anchor.created_at AND item.operation_key > anchor.operation_key))
		ORDER BY item.created_at DESC, item.operation_key
		LIMIT $7`,
		b.TenantID, prefix, after, pq.Array(generations), pq.Array(archiveTargets), b.Installation, listedCopies+1)
	if err != nil {
		return OwnCopies{}, err
	}
	defer rows.Close()

	now := time.Now()
	var last string
	for listed := 0; rows.Next(); listed++ {
		if listed == listedCopies {
			out.Next = out.Offer + "." + strings.TrimPrefix(last, prefix)
			break
		}
		var raw []byte
		if err = rows.Scan(&last, &raw); err != nil {
			return OwnCopies{}, err
		}
		var row map[string]any
		if err = json.Unmarshal(raw, &row); err != nil {
			return OwnCopies{}, err
		}
		var item OwnCopy
		if err = json.Unmarshal(raw, &item); err != nil {
			return OwnCopies{}, err
		}
		if item.BackupOperationID == "" || !validCopyDigest(item.SHA256) || item.SizeBytes <= 0 {
			continue
		}
		item.CopiesUntil = nil
		if until := targets[str(row, copyGenerationField)].Until; !until.IsZero() {
			if !now.Before(until) {
				continue
			}
			item.CopiesUntil = &until
		}
		out.Copies = append(out.Copies, item)
	}
	if err = rows.Err(); err != nil {
		return OwnCopies{}, err
	}
	return out, nil
}

// CopyDownload issues a short-lived read-only link to one completed copy after
// verifying exact tenant, owner, home, binding, installation and store
// generation against the immutable backup receipt and available managed store.
func (b *HostedCopyBinding) CopyDownload(ctx context.Context, operationID string, provider backupstore.ReadAccessProvider) (CopyDownload, error) {
	if !b.valid() || operationID == "" {
		return CopyDownload{}, ErrUnauthorized
	}
	key := backupKeyFor(b.TenantID, b.StackID, b.OwnerID, b.BindingRef, operationID)
	tx, err := b.tenantTx(ctx)
	if err != nil {
		return CopyDownload{}, err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT receipt FROM home_assistant_operations WHERE tenant_id=$1 AND operation_key=$2`, b.TenantID, key).Scan(&raw)
	_ = tx.Rollback()
	if errors.Is(err, sql.ErrNoRows) {
		return CopyDownload{}, ErrCopyNotComplete
	}
	if err != nil {
		return CopyDownload{}, err
	}
	var receipt map[string]any
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return CopyDownload{}, err
	}
	if receipt["complete"] != true {
		return CopyDownload{}, ErrCopyNotComplete
	}
	if str(receipt, copyInstallationField) != b.Installation {
		return CopyDownload{}, ErrCopyNotComplete
	}
	gen := str(receipt, copyGenerationField)
	expectedTarget, recorded := b.Generations[gen]
	target := str(receipt, "archive_target")
	if !recorded || target == "" || target != expectedTarget {
		return CopyDownload{}, ErrCopyNotComplete
	}
	archive, err := archiveReceipt(receipt)
	if err != nil {
		return CopyDownload{}, err
	}
	source := stackSource{custody: b.custody, tenant: b.TenantID, stack: b.StackID}
	link, err := source.linkForGeneration(ctx, key, target, gen, archive, CopyOwner{ID: b.OwnerID, Ended: b.Ended}, provider)
	if err != nil {
		return CopyDownload{}, err
	}
	return CopyDownload{URL: link.URL, ExpiresAt: link.ExpiresAt, SHA256: archive.SHA256, SizeBytes: archive.Bytes, ETag: archive.ETag}, nil
}
