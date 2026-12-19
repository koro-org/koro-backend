-- 000219_ingest_instagram_connections.down.sql (BE-226): the connections go with
-- their sealed tokens and their sources (the runs with them; the events they
-- gave stay, without a source). Meta still holds the clubs' grants: they remove
-- Koro in Instagram's settings. A public source paused for a connection stays
-- paused, as an admin's pause.
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM public.retention_policies WHERE code = 'instagram_connection'
  AND NOT EXISTS (SELECT 1 FROM public.destruction_logs WHERE policy_code = 'instagram_connection');
DROP TABLE ingest_instagram_deletions;
DROP TABLE ingest_instagram_withdrawals;
DROP TABLE ingest_instagram_states;
DROP TABLE ingest_instagram_connections;
DELETE FROM ingest_sources WHERE adapter = 'instagram_graph';
UPDATE ingest_sources SET paused_reason = 'admin' WHERE paused_reason IN ('connected','disconnected');
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_instagram_graph_chk,
  DROP CONSTRAINT ingest_sources_social_adapter_chk,
  ADD CONSTRAINT ingest_sources_social_adapter_chk CHECK (
    kind <> 'social' OR adapter IN ('instagram_public','x_public','facebook_public','facebook_events','tiktok_public',
                                    'linkedin_public')),
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN (
    'admin','failures','claimed','robots','content_mismatch','optout','match_review'));
COMMIT;
