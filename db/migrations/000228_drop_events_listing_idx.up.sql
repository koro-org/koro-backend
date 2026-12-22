-- 000228_drop_events_listing_idx.up.sql (BE-309). events_listing_idx
-- (000054: starts_at, id of the published events) served the public list
-- while that read published events only. The list now reads completed ones
-- too, and events_catalog_idx (000226) holds the same two leading columns
-- over a predicate that status = 'published' implies: what the old index
-- could serve, the new one serves in the same order (the door list and the
-- recommendations page published events by starts_at, id). Two indexes of one
-- order only cost every write of an event.
-- Live table: one statement, CONCURRENTLY, no BEGIN (05 §7.2).
DROP INDEX CONCURRENTLY IF EXISTS events_listing_idx;
