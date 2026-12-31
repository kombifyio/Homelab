package guardreach

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

func TestManagedRestartEligibilityRejectsAlteredResponses(t *testing.T) {
	started := time.Unix(1800000000, 0)
	makeBody := func(owner, tenant, server, id string, eligible any, expiry int64) []byte {
		raw, _ := json.Marshal(map[string]any{"schemaVersion": managedEligibilitySchema, "ownerSubject": owner,
			"tenantId": tenant, "serverId": server, "requestId": id, "eligible": eligible, "expiresAt": expiry})
		return raw
	}
	accept := makeBody("owner", "usr:owner", "node", "id", true, started.Unix()+10)
	reject := makeBody("owner", "usr:owner", "node", "id", false, started.Unix()+10)
	if yes, err := parseManagedRestartEligibility(accept, "owner", "usr:owner", "node", "id", started, started); err != nil || !yes {
		t.Fatal("positive answer", err)
	}
	if yes, err := parseManagedRestartEligibility(reject, "owner", "usr:owner", "node", "id", started, started); err != nil || yes {
		t.Fatal("negative answer", err)
	}
	cases := [][]byte{
		makeBody("other", "usr:owner", "node", "id", true, started.Unix()+10),
		makeBody("owner", "usr:other", "node", "id", true, started.Unix()+10),
		makeBody("owner", "usr:owner", "other", "id", true, started.Unix()+10),
		makeBody("owner", "usr:owner", "node", "other", true, started.Unix()+10),
		makeBody("owner", "usr:owner", "node", "id", nil, started.Unix()+10),
		makeBody("owner", "usr:owner", "node", "id", true, started.Unix()),
		makeBody("owner", "usr:owner", "node", "id", true, started.Unix()+16),
		[]byte(strings.Replace(string(accept), "\"eligible\"", "\"ELIGIBLE\"", 1)),
		[]byte(strings.TrimSuffix(string(accept), "}") + ",\"extra\":true}"),
		[]byte(strings.TrimSuffix(string(accept), "}") + ",\"eligible\":true}"),
		append(accept, []byte(` {}`)...),
	}
	for i, raw := range cases {
		if _, err := parseManagedRestartEligibility(raw, "owner", "usr:owner", "node", "id", started, started); err == nil {
			t.Fatalf("case %d accepted malformed, changed or stale answer", i)
		}
	}
}

type fakeSignInConnect struct {
	puts         []NodeUpsert
	revokes      int
	storedOrigin string
	echoOverride *string
}

func (f *fakeSignInConnect) PutNode(_ context.Context, in NodeUpsert) (*Node, error) {
	f.puts = append(f.puts, in)
	switch {
	case in.ClearSignInOrigin:
		f.storedOrigin = ""
	case in.SignInOrigin != "":
		f.storedOrigin = in.SignInOrigin
	}
	echo := f.storedOrigin
	if f.echoOverride != nil {
		echo = *f.echoOverride
	}
	return &Node{
		NodeID:            "tsn_01JABCDEFGHJKMNPQRSTVWXYZ1",
		Status:            "active",
		BindingGeneration: 1,
		SignInOrigin:      echo,
	}, nil
}

func (f *fakeSignInConnect) RevokeNode(context.Context, NodeRevoke) error {
	f.revokes++
	return nil
}

func (f *fakeSignInConnect) EndEarlierEnrollments(context.Context, string, string, string, string, string) error {
	return nil
}

func (f *fakeSignInConnect) Revocations(context.Context, int64, int) (*RevocationPage, error) {
	return &RevocationPage{}, nil
}

type fakeSignInMe struct{}

func (fakeSignInMe) EnsureRoute(context.Context, kombifyme.ManagedAddress, string, string, string, RoutePlacement, time.Time) (Route, error) {
	return Route{}, nil
}
func (fakeSignInMe) RegisterServer(context.Context, MeRegistration) error              { return nil }
func (fakeSignInMe) RevokeServer(context.Context, string, string, int64, string) error { return nil }
func (fakeSignInMe) DeregisterBinding(context.Context, kombifyme.ManagedAddress) error { return nil }

type fakeSignInIdentities struct{ subject Subject }

func (f fakeSignInIdentities) Resolve(context.Context, string, string, string) (Subject, error) {
	return f.subject, nil
}

type revocationLog struct {
	fakeSignInConnect
	events []Revocation
	after  []int64
}

func (l *revocationLog) Revocations(_ context.Context, after int64, _ int) (*RevocationPage, error) {
	l.after = append(l.after, after)
	page := &RevocationPage{NextCursor: after}
	for _, event := range l.events {
		if event.Seq > after {
			page.Events = append(page.Events, event)
			page.NextCursor = event.Seq
		}
	}
	return page, nil
}

type recordingRevoker struct {
	err     error
	revoked []string
}

func (r *recordingRevoker) RevokeGuardPairing(_ context.Context, _, workerID string, _ int64, _ time.Time) error {
	if r.err != nil {
		return r.err
	}
	r.revoked = append(r.revoked, workerID)
	return nil
}

// An owner's revoke at the edge ends exactly that server's Guard access. An
// event that could not be applied is read again, never skipped.
func TestConsumeRevocationsEndsOnlyTheRevokedServer(t *testing.T) {
	ctx := context.Background()
	const tenant, owner = "usr:auth0|owner1", "auth0|owner1"
	store := NewMemoryStore()
	for _, id := range []string{"1", "2", "3"} {
		if err := store.Enroll(ctx, Enrollment{TenantID: tenant, WorkerID: "worker-" + id, ServerID: "server-" + id,
			OwnerSubjectID: owner, ConnectTenantID: tenant}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Update(ctx, tenant, "worker-"+id, func(r *Row) bool {
			r.Generation, r.KeyThumbprint = 2, "key-"+id
			r.Connect = Target{State: TargetRegistered, Generation: 2}
			return true
		}); err != nil {
			t.Fatal(err)
		}
	}
	event := func(seq, generation int64, id, key string) Revocation {
		return Revocation{Seq: seq, TenantID: tenant, ServerID: "server-" + id, WorkerID: "worker-" + id,
			KeyThumbprint: key, BindingGeneration: generation, Reason: "owner_request", RevokedBy: owner}
	}
	log := &revocationLog{events: []Revocation{
		event(1, 1, "2", "key-2"),       // an earlier binding of server 2
		event(2, 2, "3", "another-key"), // a key server 3 never had
		event(3, 2, "1", "key-1"),
	}}
	access := &recordingRevoker{err: errors.New("database unavailable")}
	svc, err := New(Config{Store: store, Me: fakeSignInMe{}, Connect: log, Identities: fakeSignInIdentities{}, Access: access})
	if err != nil {
		t.Fatal(err)
	}
	desired := func(id string) string {
		row, err := store.Get(ctx, tenant, "worker-"+id)
		if err != nil {
			t.Fatal(err)
		}
		return string(row.Desired)
	}

	if err := svc.ConsumeRevocations(ctx); err == nil {
		t.Fatal("a revocation that ended no access was reported as applied")
	}
	if at, _ := store.Cursor(ctx, revocationCursorName); at != 0 || desired("1") == string(DesiredRevoked) {
		t.Fatalf("cursor = %d, server 1 = %s after a failed revoke; the event would be lost", at, desired("1"))
	}

	access.err = nil
	for range 2 { // the second pass is a replay without a further effect
		if err := svc.ConsumeRevocations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(access.revoked) != 1 || access.revoked[0] != "worker-1" || desired("1") != string(DesiredRevoked) {
		t.Fatalf("revoked = %v, server 1 = %s, want worker-1 once", access.revoked, desired("1"))
	}
	for _, id := range []string{"2", "3"} {
		if desired(id) != string(DesiredActive) {
			t.Fatalf("server %s lost its access through another binding's revocation", id)
		}
	}
	if last := log.after[len(log.after)-1]; last != 3 {
		t.Fatalf("last read after %d, want 3", last)
	}
}
