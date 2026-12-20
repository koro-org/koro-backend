-- 000222_create_pipeline.down.sql
-- DATA LOSS: every company's follow-up records with their notes and history.
-- Roll back only together with the code that writes them.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE pipeline_activities;
DROP TABLE pipeline_notes;
DROP TABLE pipeline_items;
-- The policies go unless a destruction record refers to them (destruction_logs
-- is append-only and keeps its policy: the row stays then).
DELETE FROM public.retention_policies WHERE code IN ('pipeline_item_closed', 'pipeline_item_stale')
  AND NOT EXISTS (SELECT 1 FROM public.destruction_logs WHERE policy_code = retention_policies.code);
COMMIT;
