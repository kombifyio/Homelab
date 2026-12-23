package db

import (
	"context"
	"database/sql"
)

// SubjectStoreErase runs the real datasubject SQLStore erase. The external
// test bridge sets it. Production builds do not compile this file.
var SubjectStoreErase func(ctx context.Context, database *sql.DB, tenant, subject string) error

// SubjectErase runs the real erasure of a subject through the executor, as a
// delivered request does. It returns what the receipt lists as deleted
// ("<id>:<rows>") and as retained ("<id>:<reason>", and "<id>:<rows>" for records), and the error that sets the receipt's state.
var SubjectErase func(ctx context.Context, database *sql.DB, subject, requestID string) (deleted, retained []string, err error)

// SubjectStoreReset runs the real datasubject SQLStore reset.
var SubjectStoreReset func(ctx context.Context, database *sql.DB, tenant, subject string) error

// SubjectStoreInventory runs the real datasubject SQLStore inventory and returns
// its live resource count and the listed datasets, in order.
var SubjectStoreInventory func(ctx context.Context, database *sql.DB, tenant, subject string) (int64, []string, error)
