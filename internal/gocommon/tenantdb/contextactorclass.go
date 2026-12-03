package tenantdb

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
)

// ActorClass classifies the verified caller of a database context.
type ActorClass string

const (
	ActorClassHuman      ActorClass = "human"
	ActorClassDelegated  ActorClass = "delegated"
	ActorClassMachine    ActorClass = "machine"
	ActorClassAutomation ActorClass = "automation"
)

// ContextActorClassSchemaSQL installs the verified actor class accessor after
// ContextSchemaSQL (and LocalContextSchemaSQL when Local credentials are used).
// Consumers may narrow the default accessor EXECUTE ACLs.
//
//go:embed sql/kombify_ctx_actor_class_v1.sql
var ContextActorClassSchemaSQL string

func validActorClass(class ActorClass) bool {
	return class == ActorClassHuman || class == ActorClassDelegated || class == ActorClassMachine || class == ActorClassAutomation
}

// decodeContextActorClass mirrors kombify_ctx.actor_class() for signed v1
// payloads: exact case-sensitive "actor_class" string key in the four allowed
// values, failing closed whenever the "act" key is present with "human".
func decodeContextActorClass(raw []byte) ActorClass {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	rawClass, ok := fields["actor_class"]
	if !ok {
		return ""
	}
	var value string
	if json.Unmarshal(rawClass, &value) != nil {
		return ""
	}
	class := ActorClass(value)
	if !validActorClass(class) {
		return ""
	}
	if _, hasAct := fields["act"]; hasAct && class == ActorClassHuman {
		return ""
	}
	return class
}

// ContextActorClassPgx reads the database-verified actor class, or an empty
// string when absent. Unexpected non-empty values fail closed.
func ContextActorClassPgx(ctx context.Context, tx PgxTxQuerier) (ActorClass, error) {
	var class *string
	if err := tx.QueryRow(ctx, `SELECT kombify_ctx.actor_class()`).Scan(&class); err != nil {
		return "", fmt.Errorf("tenantdb: verify context actor class: %w", err)
	}
	if class == nil {
		return "", nil
	}
	got := ActorClass(*class)
	if !validActorClass(got) {
		return "", ErrContextRejected
	}
	return got, nil
}
