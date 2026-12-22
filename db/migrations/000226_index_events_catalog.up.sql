-- 000226_index_events_catalog.up.sql (BE-301). The public event list reads
-- published and completed events, soonest first (events ListEvents: status
-- IN ('published','completed') ORDER BY starts_at, id, keyset on both);
-- events_listing_idx holds published events only, so every page scanned and
-- sorted the whole table. ends_at and the normalised city are key columns
-- for their filters, not for the order: the events that have ended and the
-- other cities are skipped inside the index, without a heap read or a
-- koro_norm call per row. A koro_norm index: rebuilt after an ICU major
-- upgrade, like events_trgm_idx (000002, T-41).
-- Live table: one statement, CONCURRENTLY, no BEGIN (05 §7.2).
CREATE INDEX CONCURRENTLY IF NOT EXISTS events_catalog_idx
  ON events (starts_at, id, ends_at, public.koro_norm(city)) WHERE status IN ('published','completed');
