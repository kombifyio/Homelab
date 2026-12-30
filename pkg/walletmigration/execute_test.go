package walletmigration

import (
	"context"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/walletservice"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
)

const (
	alice = "auth0|alice"
	bob   = "auth0|bob"
)

// memStore is an in-memory Store. beforeRecord runs just before a row is
// recorded and stands for a writer that changes the row after the executor
// read it.
type memStore struct {
	rows         map[rowKey]SourceRow
	stacks       map[stackKey]*memStack
	clock        int
	beforeRecord func(*memStore)
}

type memStack struct {
	owner    string
	config   map[string]any
	revision time.Time
}

func newMemStore() *memStore {
	return &memStore{rows: map[rowKey]SourceRow{}, stacks: map[stackKey]*memStack{}}
}

func (s *memStore) tick() time.Time {
	s.clock++
	return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC).Add(time.Duration(s.clock) * time.Second)
}

func (s *memStore) addRow(row SourceRow) {
	if row.CreatedAt.IsZero() {
		row.CreatedAt = s.tick()
	}
	row.UpdatedAt = s.tick()
	s.rows[rowKey{row.TenantID, row.ID}] = row
}

func (s *memStore) ListWalletRows(_ context.Context, tenant string) ([]SourceRow, error) {
	var rows []SourceRow
	for _, row := range s.rows {
		if row.TenantID == tenant {
			rows = append(rows, cloneRow(row))
		}
	}
	return rows, nil
}

func (s *memStore) ListStackCredentialRefs(_ context.Context, tenant string) ([]StackCredentialRef, error) {
	var refs []StackCredentialRef
	for key, stack := range s.stacks {
		if key.tenant != tenant {
			continue
		}
		if ref, ok := StackCredentialRefFromConfig(tenant, key.stack, stack.owner, stack.config); ok {
			ref.Revision = stack.revision
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

func (s *memStore) GetWalletRow(_ context.Context, tenant, id string) (SourceRow, error) {
	row, ok := s.rows[rowKey{tenant, id}]
	if !ok {
		return SourceRow{}, ErrSourceGone
	}
	return cloneRow(row), nil
}

func (s *memStore) RecordWalletItem(_ context.Context, tenant, id string, revision time.Time, walletItemID string) error {
	if s.beforeRecord != nil {
		s.beforeRecord(s)
	}
	key := rowKey{tenant, id}
	row, ok := s.rows[key]
	if !ok || !row.UpdatedAt.Equal(revision) {
		return ErrSourceChanged
	}
	row.Metadata[RecordedItemKey] = walletItemID
	row.UpdatedAt = s.tick()
	s.rows[key] = row
	return nil
}

func (s *memStore) BindStackCredential(_ context.Context, tenant, stackID string, revision time.Time, walletItemID string) error {
	stack, ok := s.stacks[stackKey{tenant, stackID}]
	if !ok || !stack.revision.Equal(revision) {
		return ErrSourceChanged
	}
	stack.config[StackConfigKeyCredentialItemID] = walletItemID
	stack.revision = s.tick()
	return nil
}

func cloneRow(row SourceRow) SourceRow {
	metadata := make(map[string]any, len(row.Metadata))
	for key, value := range row.Metadata {
		metadata[key] = value
	}
	row.Metadata = metadata
	return row
}

func (s *memStore) row(tenant, id string) SourceRow { return s.rows[rowKey{tenant, id}] }

// execRow is an eligible wallet_items row of an owner, secrets sealed under
// the test key.
func execRow(id, tenant, owner, kind string, metadata map[string]any) SourceRow {
	metadata["owner_id"] = owner
	return SourceRow{ID: id, TenantID: tenant, ItemType: kind, Metadata: metadata}
}

func executor(t *testing.T, fake *walletfake.Fake, store Store) Executor {
	t.Helper()
	return Executor{
		Store: store, Wallet: fake.Client(), Decrypt: testEncryptor(t).Decrypt,
		Now: func() time.Time { return time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC) },
	}
}

func resultOf(t *testing.T, report ExecuteReport, tenant, id string) RowResult {
	t.Helper()
	for _, result := range report.Results {
		if result.TenantID == tenant && result.ItemID == id {
			return result
		}
	}
	t.Fatalf("no result for %s/%s in %+v", tenant, id, report.Results)
	return RowResult{}
}

func executeAll(t *testing.T, e Executor, tenants ...string) ExecuteReport {
	t.Helper()
	report, err := e.Execute(context.Background(), Options{Tenants: tenants})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// An item an interrupted run left behind is adopted only when it reads back
// identically to the legacy value.
func TestExecuteAdoptsAnInterruptedRunsItemOnlyWhenItReadsBackIdentically(t *testing.T) {
	cases := map[string]struct {
		leftValue string
		outcome   Outcome
	}{
		"identical value is adopted": {leftValue: knownSecret, outcome: OutcomeAdopted},
		"different value is refused": {leftValue: "something-else", outcome: OutcomeFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := walletfake.New(t)
			fake.AllowCreate(alice)
			store := newMemStore()
			row := execRow("key-1", "org_a", alice, "api_key", map[string]any{"secret": sealed(t, knownSecret)})
			store.addRow(row)
			left := PlanItem(row, "org_a").Target
			leftID := fake.GrantDescribed(alice, walletservice.ItemTypeGenericSecret, left.Metadata.DisplayName, left.Metadata.Description, "account", []byte(tc.leftValue), "use", "read", "manage")

			report := executeAll(t, executor(t, fake, store), "org_a")

			recorded, _ := store.row("org_a", "key-1").Metadata[RecordedItemKey].(string)
			if result := resultOf(t, report, "org_a", "key-1"); result.Outcome != tc.outcome || len(fake.Items(alice)) != 1 {
				t.Fatalf("result %+v, items %d", result, len(fake.Items(alice)))
			}
			if adopted := tc.outcome == OutcomeAdopted; adopted != (recorded == leftID) || (!adopted && recorded != "") {
				t.Fatalf("recorded %q, left item %q", recorded, leftID)
			}
		})
	}
}

type corruptingReadBack struct{ Wallet }

func (c corruptingReadBack) Reveal(ctx context.Context, owner, itemID string) (walletservice.Secret, error) {
	delivered, err := c.Wallet.Reveal(ctx, owner, itemID)
	if err == nil && len(delivered.Bytes()) > 0 {
		delivered.Bytes()[0] ^= 0xff
	}
	return delivered, err
}

// The source row is touched only after the new item has been delivered back
// and compared; a mismatch leaves the row as it was.
func TestExecuteDoesNotRecordAnItemThatDoesNotReadBackIdentically(t *testing.T) {
	fake := walletfake.New(t)
	fake.AllowCreate(alice)
	store := newMemStore()
	store.addRow(execRow("key-1", "org_a", alice, "api_key", map[string]any{"secret": sealed(t, knownSecret)}))
	e := executor(t, fake, store)
	e.Wallet = corruptingReadBack{e.Wallet}

	report := executeAll(t, e, "org_a")

	if result := resultOf(t, report, "org_a", "key-1"); result.Outcome != OutcomeFailed || report.Complete() {
		t.Fatalf("result %+v", result)
	}
	if _, recorded := store.row("org_a", "key-1").Metadata[RecordedItemKey]; recorded {
		t.Fatal("the row records an item that did not read back identically")
	}
}
