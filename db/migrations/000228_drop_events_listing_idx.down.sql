-- 000228_drop_events_listing_idx.down.sql (BE-309): the index of 000054.
CREATE INDEX CONCURRENTLY IF NOT EXISTS events_listing_idx ON events (starts_at, id) WHERE status = 'published';
