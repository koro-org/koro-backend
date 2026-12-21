-- 000224_extend_club_inquiries.down.sql
-- DATA LOSS: every report on an inquiry's message with what it kept, and
-- every host's blocks. An ended correspondence becomes a declined inquiry:
-- 000223 knows no closed accepted one, and it must stay closed. Roll back
-- only together with the code that writes them.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE club_inquiry_report_messages;
DROP TABLE club_inquiry_reports;
DELETE FROM content_reports WHERE target_type = 'club_inquiry_message';
ALTER TABLE content_reports
  DROP CONSTRAINT content_reports_target_type_chk,
  ADD CONSTRAINT content_reports_target_type_chk CHECK (target_type IN ('post','org','message'));
DROP TABLE club_inquiry_blocks;

UPDATE club_inquiries SET status = 'declined', ended_by_side = NULL WHERE status = 'accepted' AND closed_at IS NOT NULL;
DROP INDEX club_inquiries_declined_idx;
DROP INDEX club_inquiries_open_event_uq;
DROP INDEX club_inquiries_open_host_uq;
CREATE UNIQUE INDEX club_inquiries_open_event_uq ON club_inquiries (org_id, event_id)
  WHERE event_id IS NOT NULL AND status IN ('sent','seen','accepted');
CREATE UNIQUE INDEX club_inquiries_open_host_uq ON club_inquiries (org_id, host_org_id)
  WHERE event_id IS NULL AND event_title_snapshot IS NULL AND status IN ('sent','seen','accepted');
ALTER TABLE club_inquiries
  DROP CONSTRAINT club_inquiries_ended_by_status_chk,
  DROP CONSTRAINT club_inquiries_accepted_chk,
  ADD CONSTRAINT club_inquiries_accepted_chk CHECK (status <> 'accepted' OR (responded_at IS NOT NULL AND closed_at IS NULL)),
  DROP COLUMN ended_by_side;
COMMIT;
