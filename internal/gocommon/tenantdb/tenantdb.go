// Package tenantdb binds Postgres row-level security to a verified tenant
// context and asserts that database roles cannot escape it.
//
// Isolation holds by construction, even when service code is faulty
// (D-2026-10-22-02, docs/TENANT-ISOLATION.md):
//
//   - The tenant context is a signed context token minted by the trusted
//     issuer (the managed edge) from the authenticated principal. Services
//     forward it (ContextTokenMiddleware, WithContextTx) but never hold a
//     signing key. The database verifies it in kombify_ctx.verified_context()
//     (ContextSchemaSQL) and RLS policies read only kombify_ctx.subject() and
//     kombify_ctx.org_id(). A missing, forged, expired or foreign-audience
//     token matches zero rows, so service code cannot assert, forge or widen
//     the tenant context.
//   - No setting widens access. Cross-tenant system work runs under separate
//     system roles with their own credentials and policies targeted TO them
//     (AssertSystemRole, OpenSystemDB).
//   - Every service calls AssertRuntimeRole at boot and refuses to start when
//     its role is a superuser, bypasses RLS, owns objects, can run DDL or can
//     SET ROLE.
package tenantdb

import "errors"

var (
	// ErrNoIdentity indicates that ctx carries no authenticated identity.
	ErrNoIdentity = errors.New("tenantdb: no identity in context")
	// ErrNoUserID indicates that the context identity has an empty UserID.
	ErrNoUserID = errors.New("tenantdb: identity has no UserID")
)
