package db

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestIntegrationMigrateSerializesConcurrentStarters(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	// Migrations 151+ qualify public.* explicitly and require a non-bypass
	// owner, so concurrent starters share one fresh isolated database.
	target, _, _ := newForwardBatchDatabase(t, ctx, dsn)
	target.SetMaxOpenConns(2)

	starters := []*DB{target, target}
	start := make(chan struct{})
	errs := make(chan error, len(starters))
	var wg sync.WaitGroup
	for index, starter := range starters {
		wg.Add(1)
		go func(index int, starter *DB) {
			defer wg.Done()
			<-start
			if err := starter.Migrate(ctx); err != nil {
				errs <- fmt.Errorf("starter %d: %w", index+1, err)
			}
		}(index, starter)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	var applied, distinct int
	if err := starters[0].QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT version)
		FROM schema_migrations
	`).Scan(&applied, &distinct); err != nil {
		t.Fatalf("read migration tracker: %v", err)
	}
	if applied == 0 || applied != distinct {
		t.Fatalf("migration tracker rows = %d, distinct versions = %d", applied, distinct)
	}
	assertMigrationCountMatchesEmbeddedFiles(t, applied)
}

func assertMigrationCountMatchesEmbeddedFiles(t *testing.T, applied int) {
	t.Helper()
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	want := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			want++
		}
	}
	if applied != want {
		t.Fatalf("applied migrations = %d, want %d embedded files", applied, want)
	}
}
