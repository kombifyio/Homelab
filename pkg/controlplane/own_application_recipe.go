package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// OwnApplicationRecipe is one proven app recipe of a tenant
// (pkg/apprecipe, homelab.app-recipe/v1). The writer has already taken every
// address, answer and secret of the person out of it.
type OwnApplicationRecipe struct {
	TenantID string
	Key      string
	// OwnerSubjectID is who created the application last. The row is theirs
	// for an erasure of the account; the whole tenant reads the recipe.
	OwnerSubjectID string
	Recipe         json.RawMessage
	ProvenAt       time.Time
}

// OwnApplicationRecipeStore keeps the latest proof of each application.
type OwnApplicationRecipeStore interface {
	PutOwnApplicationRecipe(ctx context.Context, recipe OwnApplicationRecipe) error
	// GetOwnApplicationRecipe returns ErrNotFound without one.
	GetOwnApplicationRecipe(ctx context.Context, tenantID, key string) (*OwnApplicationRecipe, error)
	// ListOwnApplicationRecipes returns the newest proof first.
	ListOwnApplicationRecipes(ctx context.Context, tenantID string) ([]OwnApplicationRecipe, error)
}

const (
	maxOwnApplicationRecipes     = 200
	maxOwnApplicationRecipeBytes = 128 << 10
)

var ownApplicationRecipeKey = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// PutOwnApplicationRecipe stores one proof, replaces an older one of the same
// application and keeps the newest maxOwnApplicationRecipes of the tenant.
func (s *PostgresStore) PutOwnApplicationRecipe(ctx context.Context, recipe OwnApplicationRecipe) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, owner := strings.TrimSpace(recipe.TenantID), strings.TrimSpace(recipe.OwnerSubjectID)
	if tenantID == "" || owner == "" || len(recipe.Key) > 64 || !ownApplicationRecipeKey.MatchString(recipe.Key) ||
		recipe.ProvenAt.IsZero() || len(recipe.Recipe) > maxOwnApplicationRecipeBytes || !json.Valid(recipe.Recipe) {
		return fmt.Errorf("controlplane: tenant, owner, key, time and a bounded recipe are required")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO own_application_recipes (tenant_id, recipe_key, owner_subject_id, recipe_json, proven_at)
			VALUES ($1, $2, $3, $4::jsonb, $5)
			ON CONFLICT (tenant_id, recipe_key) DO UPDATE SET
				owner_subject_id = EXCLUDED.owner_subject_id, recipe_json = EXCLUDED.recipe_json, proven_at = EXCLUDED.proven_at
			WHERE own_application_recipes.proven_at <= EXCLUDED.proven_at
		`, tenantID, recipe.Key, owner, string(recipe.Recipe), recipe.ProvenAt.UTC()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			DELETE FROM own_application_recipes WHERE tenant_id = $1 AND recipe_key IN (
				SELECT recipe_key FROM own_application_recipes WHERE tenant_id = $1
				ORDER BY proven_at DESC, recipe_key OFFSET $2)
		`, tenantID, maxOwnApplicationRecipes)
		return err
	})
}

const ownApplicationRecipeColumns = `tenant_id, recipe_key, owner_subject_id, recipe_json::text, proven_at`

func scanOwnApplicationRecipe(row rowScanner) (*OwnApplicationRecipe, error) {
	var out OwnApplicationRecipe
	var raw string
	if err := row.Scan(&out.TenantID, &out.Key, &out.OwnerSubjectID, &raw, &out.ProvenAt); err != nil {
		return nil, err
	}
	out.Recipe = json.RawMessage(raw)
	return &out, nil
}

func (s *PostgresStore) GetOwnApplicationRecipe(ctx context.Context, tenantID, key string) (*OwnApplicationRecipe, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" || len(key) > 64 || !ownApplicationRecipeKey.MatchString(key) {
		return nil, ErrNotFound
	}
	var out *OwnApplicationRecipe
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		out, err = scanOwnApplicationRecipe(tx.QueryRowContext(ctx,
			`SELECT `+ownApplicationRecipeColumns+` FROM own_application_recipes WHERE tenant_id = $1 AND recipe_key = $2`, tenantID, key))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return out, err
}

func (s *PostgresStore) ListOwnApplicationRecipes(ctx context.Context, tenantID string) ([]OwnApplicationRecipe, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant is required")
	}
	out := []OwnApplicationRecipe{}
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+ownApplicationRecipeColumns+`
			FROM own_application_recipes WHERE tenant_id = $1 ORDER BY proven_at DESC, recipe_key LIMIT $2`, tenantID, maxOwnApplicationRecipes)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			recipe, err := scanOwnApplicationRecipe(rows)
			if err != nil {
				return err
			}
			out = append(out, *recipe)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var _ OwnApplicationRecipeStore = (*PostgresStore)(nil)
