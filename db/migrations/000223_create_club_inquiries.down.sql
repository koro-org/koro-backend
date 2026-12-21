-- 000223_create_club_inquiries.down.sql
-- DATA LOSS: every inquiry of a company to a club or university and the
-- messages exchanged about it. Roll back only together with the code that
-- writes them.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE club_inquiry_messages;
DROP TABLE club_inquiries;
-- The policy goes unless a destruction record refers to it (destruction_logs
-- is append-only and keeps its policy: the row stays then).
DELETE FROM public.retention_policies WHERE code = 'club_inquiry_closed'
  AND NOT EXISTS (SELECT 1 FROM public.destruction_logs WHERE policy_code = 'club_inquiry_closed');
COMMIT;
