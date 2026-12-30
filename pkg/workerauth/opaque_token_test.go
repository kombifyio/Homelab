package workerauth

import "testing"

func TestDeriveOpaqueTokenIsDeterministicAndFullyBound(t *testing.T) {
	t.Parallel()

	secret := []byte("unit-test-worker-token-secret")
	base := OpaqueTokenContext{
		TenantID: "tenant-1", OwnerID: "owner-1", StackID: "stack-1",
		ServerID: "server-1", RuntimeAgentID: "runtime-1",
		RequestDigest: "request-digest", IdempotencyKey: "connect-attempt-1",
		Generation: 1,
	}
	first, err := DeriveOpaqueToken(secret, base)
	if err != nil {
		t.Fatalf("derive first token: %v", err)
	}
	second, err := DeriveOpaqueToken(secret, base)
	if err != nil {
		t.Fatalf("derive replay token: %v", err)
	}
	if first != second || !IsOpaqueToken(first) {
		t.Fatalf("deterministic opaque token mismatch: first=%q second=%q", first, second)
	}

	mutations := []struct {
		name string
		edit func(*OpaqueTokenContext)
	}{
		{name: "tenant", edit: func(ctx *OpaqueTokenContext) { ctx.TenantID = "tenant-2" }},
		{name: "owner", edit: func(ctx *OpaqueTokenContext) { ctx.OwnerID = "owner-2" }},
		{name: "stack", edit: func(ctx *OpaqueTokenContext) { ctx.StackID = "stack-2" }},
		{name: "server", edit: func(ctx *OpaqueTokenContext) { ctx.ServerID = "server-2" }},
		{name: "worker", edit: func(ctx *OpaqueTokenContext) { ctx.RuntimeAgentID = "runtime-2" }},
		{name: "request", edit: func(ctx *OpaqueTokenContext) { ctx.RequestDigest = "other-request" }},
		{name: "idempotency", edit: func(ctx *OpaqueTokenContext) { ctx.IdempotencyKey = "connect-attempt-2" }},
		{name: "generation", edit: func(ctx *OpaqueTokenContext) { ctx.Generation = 2 }},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			changed := base
			mutation.edit(&changed)
			token, deriveErr := DeriveOpaqueToken(secret, changed)
			if deriveErr != nil {
				t.Fatalf("derive changed token: %v", deriveErr)
			}
			if token == first {
				t.Fatalf("%s change did not change credential", mutation.name)
			}
		})
	}
}
