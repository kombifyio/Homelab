package appreleases

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrWatermarkRejected = errors.New("appreleases: feed watermark rejected")

type FeedWatermark struct {
	FeedKey     string
	Sequence    int64
	IndexSHA256 string
	GeneratedAt time.Time
}

type FeedWatermarkStore interface {
	CommitWatermark(context.Context, FeedWatermark) error
}

type PostgresFeedWatermarkStore struct{ DB *sql.DB }

// CommitWatermark advances the generation every replica must decide from.
// updated_at is the moment a new generation took over, read after the row
// lock, so a dispatch that held the previous one orders strictly before it.
func (store PostgresFeedWatermarkStore) CommitWatermark(ctx context.Context, watermark FeedWatermark) error {
	if store.DB == nil || watermark.FeedKey == "" || watermark.Sequence <= 0 || watermark.IndexSHA256 == "" || watermark.GeneratedAt.IsZero() {
		return ErrWatermarkRejected
	}
	result, err := store.DB.ExecContext(ctx, `INSERT INTO app_releases_feed_watermarks
		(feed_key, last_sequence, last_index_sha256, last_generated_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (feed_key) DO UPDATE SET last_sequence = EXCLUDED.last_sequence,
		last_index_sha256 = EXCLUDED.last_index_sha256, last_generated_at = EXCLUDED.last_generated_at,
		updated_at = CASE WHEN app_releases_feed_watermarks.last_sequence = EXCLUDED.last_sequence
			THEN app_releases_feed_watermarks.updated_at ELSE clock_timestamp() END
		WHERE app_releases_feed_watermarks.last_sequence < EXCLUDED.last_sequence OR
		(app_releases_feed_watermarks.last_sequence = EXCLUDED.last_sequence AND
		app_releases_feed_watermarks.last_index_sha256 = EXCLUDED.last_index_sha256 AND
		app_releases_feed_watermarks.last_generated_at = EXCLUDED.last_generated_at)`, watermark.FeedKey, watermark.Sequence, watermark.IndexSHA256, watermark.GeneratedAt)
	if err != nil {
		return fmt.Errorf("appreleases: commit watermark: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("appreleases: watermark result: %w", err)
	}
	if count != 1 {
		return ErrWatermarkRejected
	}
	return nil
}
