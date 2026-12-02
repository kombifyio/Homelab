SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE app_releases_feed_watermarks (
    feed_key text PRIMARY KEY,
    last_sequence bigint NOT NULL,
    last_index_sha256 text NOT NULL,
    last_generated_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

GRANT SELECT, INSERT, UPDATE ON app_releases_feed_watermarks TO techstack_application;
