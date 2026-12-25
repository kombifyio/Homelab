package controlplane

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/lib/pq"
)

const householdProjectionColumns = `tenant_id, owner_subject_id, cloud_subject, revision, action, effect_digest,
	username, stack_id, agent_id, stackkit_instance_id`

func scanHouseholdProjection(row rowScanner) (*HouseholdProjectionBinding, error) {
	var b HouseholdProjectionBinding
	err := row.Scan(&b.TenantID, &b.OwnerSubjectID, &b.CloudSubject, &b.Revision, &b.Action, &b.EffectDigest,
		&b.Username, &b.StackID, &b.AgentID, &b.StackKitInstanceID)
	return &b, err
}

// A person who deleted their account leaves an anonymous removal in the
// household of somebody else (migration 258): the row names them only by the
// digest of the pair, which is also their projection key on the owner's server.
const erasedHouseholdSubjectPrefix = "erased:"

// ErasedHouseholdSubject is the cloud subject of that anonymous row.
func ErasedHouseholdSubject(owner, subject string) string {
	return erasedHouseholdSubjectPrefix + householdDigest(owner+"\n"+subject)
}

func householdDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func householdMemberUsername(subject string) string {
	return "member-" + householdDigest(subject)[:20]
}

// restoreHouseholdSubject gives an anonymous row the person its caller asked
// for, in memory only. An anonymous row keeps a server only when the user name
// there follows from the account id, so a late removal still finds the account.
func restoreHouseholdSubject(b *HouseholdProjectionBinding, subject string) (erased bool) {
	if b.CloudSubject != ErasedHouseholdSubject(b.OwnerSubjectID, subject) {
		return false
	}
	b.CloudSubject, b.Username = subject, householdMemberUsername(subject)
	return true
}

// User work requires the canonical owner context. Durable projection work uses
// only the separate verified SQL login; app GUCs never grant system authority.
func (s *PostgresStore) withHouseholdProjection(ctx context.Context, intent HouseholdProjectionIntent, fn func(*sql.Tx) error) error {
	if s == nil || s.db == nil || ctx == nil ||
		intent.TenantID == "" || intent.OwnerSubjectID == "" || intent.CloudSubject == "" || intent.OwnerSubjectID == intent.CloudSubject {
		return ErrHouseholdProjectionUnavailable
	}
	return s.withTenant(ctx, intent.TenantID, func(tx *sql.Tx) error {
		if tenantdb.ContextTokenFromContext(ctx) == "" {
			if err := verifyHouseholdSystemScope(ctx, tx, intent); err != nil {
				return err
			}
		} else {
			var subject, tenant sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT kombify_ctx.subject(), kombify_ctx.org_id()`).Scan(&subject, &tenant); err != nil {
				return err
			}
			if !subject.Valid || !tenant.Valid || subject.String != intent.OwnerSubjectID || tenant.String != intent.TenantID {
				return ErrHouseholdProjectionUnavailable
			}
		}
		key := sha256.Sum256([]byte(intent.TenantID + "\x00" + intent.OwnerSubjectID + "\x00" + intent.CloudSubject))
		// Hash before sending PostgreSQL text (the composite contains NULs).
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, hex.EncodeToString(key[:])); err != nil {
			return err
		}
		return fn(tx)
	})
}

// loadHouseholdProjection returns the pair's binding and the cloud subject its
// row is stored under: the account id, or its anonymous form.
func loadHouseholdProjection(ctx context.Context, tx *sql.Tx, intent HouseholdProjectionIntent) (*HouseholdProjectionBinding, string, error) {
	b, err := scanHouseholdProjection(tx.QueryRowContext(ctx, `SELECT `+householdProjectionColumns+`
		FROM household_projection_bindings WHERE tenant_id=$1 AND owner_subject_id=$2 AND cloud_subject IN ($3,$4)
		ORDER BY cloud_subject=$3 DESC LIMIT 1 FOR UPDATE`,
		intent.TenantID, intent.OwnerSubjectID, intent.CloudSubject, ErasedHouseholdSubject(intent.OwnerSubjectID, intent.CloudSubject)))
	if err != nil {
		return nil, "", err
	}
	stored := b.CloudSubject
	restoreHouseholdSubject(b, intent.CloudSubject)
	return b, stored, nil
}

// forgetHouseholdCommands drops the settled household commands that name one of
// the users, and what their attempts repeat of them. An unsettled command keeps
// both, because its attempt still fences the next one.
func forgetHouseholdCommands(ctx context.Context, tx *sql.Tx, tenant string, usernames []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM typed_agent_commands WHERE tenant_id=$1 AND state IN ('completed','failed')
		AND command_json->>'householdUsername' = ANY($2)`, tenant, pq.Array(usernames)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE household_projection_attempts a SET command_json='{}'
		WHERE tenant_id=$1 AND command_json->>'householdUsername' = ANY($2)
			AND NOT EXISTS (SELECT 1 FROM typed_agent_commands c WHERE c.tenant_id=a.tenant_id AND c.command_id=a.command_id)`, tenant, pq.Array(usernames))
	return err
}

// ForgetErasedHouseholdCommands does so for the accounts a cleanup removed, when
// the person left only an anonymous row.
func (s *HouseholdSystemStore) ForgetErasedHouseholdCommands(ctx context.Context, tenant, owner, subject string, usernames []string) error {
	return s.withHouseholdProjection(ctx, HouseholdProjectionIntent{TenantID: tenant, OwnerSubjectID: owner, CloudSubject: subject}, func(tx *sql.Tx) error {
		var erased bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM household_projection_bindings
			WHERE tenant_id=$1 AND owner_subject_id=$2 AND cloud_subject=$3)`, tenant, owner, ErasedHouseholdSubject(owner, subject)).Scan(&erased); err != nil || !erased {
			return err
		}
		return forgetHouseholdCommands(ctx, tx, tenant, usernames)
	})
}

func checkHouseholdProjection(current *HouseholdProjectionBinding, expected HouseholdProjectionIntent) error {
	if current.Revision > expected.Revision {
		return ErrHouseholdProjectionStale
	}
	if current.HouseholdProjectionIntent != expected {
		return ErrHouseholdProjectionConflict
	}
	return nil
}

func (s *PostgresStore) AcceptHouseholdProjection(ctx context.Context, intent HouseholdProjectionIntent) (*HouseholdProjectionBinding, error) {
	digest, err := hex.DecodeString(intent.EffectDigest)
	if err != nil || len(digest) != sha256.Size || intent.EffectDigest != strings.ToLower(intent.EffectDigest) ||
		intent.Revision == 0 || intent.Revision > math.MaxInt64 || (intent.Action != "add" && intent.Action != "remove") {
		return nil, ErrHouseholdProjectionConflict
	}
	var out *HouseholdProjectionBinding
	err = s.withHouseholdProjection(ctx, intent, func(tx *sql.Tx) error {
		current, stored, err := loadHouseholdProjection(ctx, tx, intent)
		if errors.Is(err, sql.ErrNoRows) {
			// Adopt a legacy reference exactly once, under the same pair lock.
			// Several legacy targets need explicit reconciliation, not a guess.
			rows, err := tx.QueryContext(ctx, `SELECT stack_id, username FROM household_identity_refs
				WHERE tenant_id=$1 AND owner_subject_id=$2 AND cloud_subject=$3 ORDER BY stack_id FOR UPDATE`,
				intent.TenantID, intent.OwnerSubjectID, intent.CloudSubject)
			if err != nil {
				return err
			}
			current = &HouseholdProjectionBinding{HouseholdProjectionIntent: intent, Username: householdMemberUsername(intent.CloudSubject)}
			count := 0
			for rows.Next() {
				count++
				if err := rows.Scan(&current.StackID, &current.Username); err != nil {
					rows.Close()
					return err
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			if count > 1 {
				return ErrHouseholdProjectionConflict
			}
			subject, username := intent.CloudSubject, current.Username
			if intent.Action == "remove" && count == 0 {
				// Nothing here knows the person, who may have deleted their
				// account before this removal arrived. The generation is kept
				// without naming them; a later add takes the row over.
				subject = ErasedHouseholdSubject(intent.OwnerSubjectID, intent.CloudSubject)
				username = "removed-" + strings.TrimPrefix(subject, erasedHouseholdSubjectPrefix)[:20]
			}
			out, err = scanHouseholdProjection(tx.QueryRowContext(ctx, `INSERT INTO household_projection_bindings
				(tenant_id, owner_subject_id, cloud_subject, revision, action, effect_digest, username, stack_id)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+householdProjectionColumns,
				intent.TenantID, intent.OwnerSubjectID, subject, intent.Revision, intent.Action, intent.EffectDigest, username, current.StackID))
			if err == nil {
				restoreHouseholdSubject(out, intent.CloudSubject)
			}
			return err
		}
		if err != nil {
			return err
		}
		if intent.Revision <= current.Revision {
			if err := checkHouseholdProjection(current, intent); err != nil {
				return err
			}
			out = current
			return nil
		}
		if stored != intent.CloudSubject && intent.Action == "add" {
			// The same person is a member again.
			out, err = scanHouseholdProjection(tx.QueryRowContext(ctx, `UPDATE household_projection_bindings
				SET revision=$4, action=$5, effect_digest=$6, cloud_subject=$7, username=$8, updated_at=now()
				WHERE tenant_id=$1 AND owner_subject_id=$2 AND cloud_subject=$3 RETURNING `+householdProjectionColumns,
				intent.TenantID, intent.OwnerSubjectID, stored, intent.Revision, intent.Action, intent.EffectDigest, intent.CloudSubject, current.Username))
			return err
		}
		out, err = scanHouseholdProjection(tx.QueryRowContext(ctx, `UPDATE household_projection_bindings
			SET revision=$4, action=$5, effect_digest=$6, updated_at=now()
			WHERE tenant_id=$1 AND owner_subject_id=$2 AND cloud_subject=$3 RETURNING `+householdProjectionColumns,
			intent.TenantID, intent.OwnerSubjectID, stored, intent.Revision, intent.Action, intent.EffectDigest))
		if err == nil {
			restoreHouseholdSubject(out, intent.CloudSubject)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) BindHouseholdProjectionTarget(ctx context.Context, expected HouseholdProjectionBinding, stackID, agentID, instanceID string) (*HouseholdProjectionBinding, error) {
	if strings.TrimSpace(stackID) == "" || strings.TrimSpace(agentID) == "" || strings.TrimSpace(instanceID) == "" {
		return nil, ErrHouseholdProjectionConflict
	}
	var out *HouseholdProjectionBinding
	err := s.withHouseholdProjection(ctx, expected.HouseholdProjectionIntent, func(tx *sql.Tx) error {
		current, stored, err := loadHouseholdProjection(ctx, tx, expected.HouseholdProjectionIntent)
		if err != nil {
			return err
		}
		if err := checkHouseholdProjection(current, expected.HouseholdProjectionIntent); err != nil {
			return err
		}
		if current.AgentID != "" {
			// Another identical request may have won target selection. Always
			// return that committed target, never dispatch the losing proposal.
			out = current
			return nil
		}
		if current.Username != expected.Username || (current.StackID != "" && current.StackID != stackID) ||
			(current.StackID == "" && current.Action != "add") {
			return ErrHouseholdProjectionConflict
		}
		out, err = scanHouseholdProjection(tx.QueryRowContext(ctx, `UPDATE household_projection_bindings
			SET stack_id=$4, agent_id=$5, stackkit_instance_id=$6, updated_at=now()
			WHERE tenant_id=$1 AND owner_subject_id=$2 AND cloud_subject=$3 RETURNING `+householdProjectionColumns,
			current.TenantID, current.OwnerSubjectID, stored, stackID, agentID, instanceID))
		if err == nil {
			restoreHouseholdSubject(out, current.CloudSubject)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) CompleteHouseholdProjection(ctx context.Context, expected HouseholdProjectionBinding, email, displayName string) (*HomelabIdentityRef, error) {
	var out *HomelabIdentityRef
	err := s.withHouseholdProjection(ctx, expected.HouseholdProjectionIntent, func(tx *sql.Tx) error {
		current, stored, err := loadHouseholdProjection(ctx, tx, expected.HouseholdProjectionIntent)
		if err != nil {
			return err
		}
		if err := checkHouseholdProjection(current, expected.HouseholdProjectionIntent); err != nil {
			return err
		}
		if *current != expected || current.StackID == "" || current.AgentID == "" {
			return ErrHouseholdProjectionConflict
		}
		if current.Action == "remove" {
			_, err = tx.ExecContext(ctx, `DELETE FROM household_identity_refs
				WHERE tenant_id=$1 AND stack_id=$2 AND cloud_subject=$3 AND owner_subject_id=$4`,
				current.TenantID, current.StackID, current.CloudSubject, current.OwnerSubjectID)
			if err != nil || stored == current.CloudSubject || tenantdb.ContextTokenFromContext(ctx) != "" {
				return err
			}
			// Only the household worker sends these commands and reads them.
			return forgetHouseholdCommands(ctx, tx, current.TenantID, []string{current.Username})
		}
		ref, err := normalizeHouseholdRef(HomelabIdentityRef{TenantID: current.TenantID, StackID: current.StackID,
			Username: current.Username, OwnerSubjectID: current.OwnerSubjectID, CloudSubject: current.CloudSubject,
			Email: email, DisplayName: displayName})
		if err != nil {
			return err
		}
		// This remains the sole link authority. Existing verified links stay
		// linked; a new or recreated reference is only invited.
		out, err = scanHouseholdRef(tx.QueryRowContext(ctx, `INSERT INTO household_identity_refs
			(tenant_id, stack_id, idp, username, role, owner_subject_id, cloud_subject, email, display_name, status)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'invited')
			ON CONFLICT (tenant_id, stack_id, cloud_subject) DO UPDATE SET
				email=EXCLUDED.email, display_name=EXCLUDED.display_name
			WHERE household_identity_refs.owner_subject_id=EXCLUDED.owner_subject_id
				AND household_identity_refs.username=EXCLUDED.username
			RETURNING `+householdRefColumns,
			ref.TenantID, ref.StackID, ref.IdP, ref.Username, ref.Role, ref.OwnerSubjectID, ref.CloudSubject, ref.Email, ref.DisplayName))
		if errors.Is(err, sql.ErrNoRows) || isUniqueViolation(err) {
			return ErrHouseholdProjectionConflict
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var _ HouseholdProjectionStore = (*PostgresStore)(nil)
