package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/datasubject"
	"github.com/kombifyio/homelab/pkg/db"
)

func init() {
	db.SubjectStoreErase = func(ctx context.Context, database *sql.DB, tenant, subject string) error {
		_, err := (&datasubject.SQLStore{DB: database}).Erase(ctx, datasubject.Principal{TenantID: tenant, Subject: subject})
		return err
	}
	db.SubjectStoreReset = func(ctx context.Context, database *sql.DB, tenant, subject string) error {
		_, err := (&datasubject.SQLStore{DB: database}).Reset(ctx, datasubject.Principal{TenantID: tenant, Subject: subject})
		return err
	}
	db.SubjectErase = func(ctx context.Context, database *sql.DB, subject, requestID string) ([]string, []string, error) {
		executor := &datasubject.StoreExecutor{Directory: &datasubject.SQLDirectory{DB: database}, Store: &datasubject.SQLStore{DB: database}, EvidenceRetention: time.Hour}
		out, err := executor.Erase(ctx, datasubject.SubjectRefFor(subject), requestID)
		var deleted, retained []string
		for _, dataset := range out.Datasets {
			if row := fmt.Sprintf("%s:%d", dataset.ID, dataset.Rows); dataset.Action == "retained" {
				retained = append(retained, row)
			} else {
				deleted = append(deleted, row)
			}
		}
		for _, kept := range out.Retained {
			if !kept.RetainedUntil.IsZero() {
				retained = append(retained, kept.ID+":"+kept.Reason)
			}
		}
		return deleted, retained, err
	}
	db.SubjectStoreInventory = func(ctx context.Context, database *sql.DB, tenant, subject string) (int64, []string, error) {
		inventory, err := (&datasubject.SQLStore{DB: database}).Inventory(ctx, datasubject.Principal{TenantID: tenant, Subject: subject})
		datasets := make([]string, 0, len(inventory.Tables))
		for _, rows := range inventory.Tables {
			datasets = append(datasets, rows.Table)
		}
		return inventory.LiveResources, datasets, err
	}
}
