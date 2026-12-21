-- 000224_extend_club_inquiries.up.sql (BE-292; what BE-289 left out: reports,
-- the end of a correspondence, a host's blocks and the pause after a
-- decline). Behind MESSAGING_CLUB_INQUIRIES_ENABLED like 000223.
-- * club_inquiries.ended_by_side: either side ends an accepted
--   correspondence. The inquiry stays accepted (the host's answer never
--   changes) and is closed at closed_at, from when its retention counts
--   (last_activity_at, club_inquiry_closed). Open is closed_at IS NULL for
--   every status, so the two open uniquenesses follow it: an ended
--   correspondence leaves its place to a new inquiry.
-- * club_inquiries_declined_idx serves the pause after a decline (a
--   company's inquiry without an event to a host that declined one).
-- * club_inquiry_blocks: a club or university takes no inquiry from a
--   company. Organizations only: who blocked is in the audit trail.
-- * Reports: a member of either side reports a message of the other one. As
--   for the conversations (000174) the report is the feed's (content_reports,
--   target_type 'club_inquiry_message', target_id = the message) and what was
--   reported is copied here in its transaction: the subject, the message and
--   at most the 5 before it. No FK to the inquiry or the message: they may
--   go first. Written once (no UPDATE for app_rw), gone with the report
--   (CASCADE: content_report retention, the reporter's erasure).
--   sender_user_id is never shown to a moderator: it keeps the writer of the
--   reported message away from the report and lets the KVKK erasure count
--   what stays; NULL when the writer was erased before the report.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE club_inquiries
  ADD COLUMN ended_by_side text CONSTRAINT club_inquiries_ended_by_side_chk CHECK (ended_by_side IN ('company','host')),
  DROP CONSTRAINT club_inquiries_accepted_chk,
  ADD CONSTRAINT club_inquiries_accepted_chk CHECK (status <> 'accepted' OR (responded_at IS NOT NULL
    AND num_nulls(closed_at, ended_by_side) IN (0, 2))),
  ADD CONSTRAINT club_inquiries_ended_by_status_chk CHECK (status = 'accepted' OR ended_by_side IS NULL);
DROP INDEX club_inquiries_open_event_uq;
DROP INDEX club_inquiries_open_host_uq;
CREATE UNIQUE INDEX club_inquiries_open_event_uq ON club_inquiries (org_id, event_id)
  WHERE event_id IS NOT NULL AND closed_at IS NULL;
CREATE UNIQUE INDEX club_inquiries_open_host_uq ON club_inquiries (org_id, host_org_id)
  WHERE event_id IS NULL AND event_title_snapshot IS NULL AND closed_at IS NULL;
CREATE INDEX club_inquiries_declined_idx ON club_inquiries (org_id, host_org_id, responded_at)
  WHERE event_id IS NULL AND event_title_snapshot IS NULL AND status = 'declined';

CREATE TABLE club_inquiry_blocks (
  host_org_id       uuid NOT NULL,
  host_org_kind     text NOT NULL CONSTRAINT club_inquiry_blocks_host_org_kind_chk CHECK (host_org_kind IN ('club','university')),
  company_org_id    uuid NOT NULL,
  company_org_kind  text NOT NULL DEFAULT 'company' CONSTRAINT club_inquiry_blocks_company_org_kind_chk CHECK (company_org_kind = 'company'),
  created_at        timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (host_org_id, company_org_id),
  CONSTRAINT club_inquiry_blocks_host_fkey FOREIGN KEY (host_org_id, host_org_kind) REFERENCES organizations (id, kind),
  CONSTRAINT club_inquiry_blocks_company_fkey FOREIGN KEY (company_org_id, company_org_kind) REFERENCES organizations (id, kind)
);
CREATE INDEX club_inquiry_blocks_newest_idx  ON club_inquiry_blocks (host_org_id, created_at DESC, company_org_id DESC);
CREATE INDEX club_inquiry_blocks_company_idx ON club_inquiry_blocks (company_org_id);
GRANT SELECT, INSERT, DELETE ON club_inquiry_blocks TO app_rw;

ALTER TABLE content_reports
  DROP CONSTRAINT content_reports_target_type_chk,
  ADD CONSTRAINT content_reports_target_type_chk CHECK (target_type IN ('post','org','message','club_inquiry_message'));

CREATE TABLE club_inquiry_reports (
  report_id      uuid PRIMARY KEY,
  report_type    text NOT NULL DEFAULT 'club_inquiry_message'
                   CONSTRAINT club_inquiry_reports_report_type_chk CHECK (report_type = 'club_inquiry_message'),
  message_id     uuid NOT NULL,                       -- the reported message (no FK: the inquiry may go first)
  inquiry_id     uuid NOT NULL,                       -- no FK, as message_id
  org_id         uuid NOT NULL CONSTRAINT club_inquiry_reports_org_id_fkey REFERENCES organizations (id),
  host_org_id    uuid NOT NULL CONSTRAINT club_inquiry_reports_host_org_id_fkey REFERENCES organizations (id),
  reported_side  text NOT NULL CONSTRAINT club_inquiry_reports_reported_side_chk CHECK (reported_side IN ('company','host')),
  subject        text NOT NULL CONSTRAINT club_inquiry_reports_subject_chk CHECK (char_length(subject) BETWEEN 3 AND 120),
  taken_at       timestamptz NOT NULL,
  CONSTRAINT club_inquiry_reports_report_fkey FOREIGN KEY (report_id, report_type, message_id)
    REFERENCES content_reports (id, target_type, target_id) ON DELETE CASCADE
);
CREATE INDEX club_inquiry_reports_org_idx  ON club_inquiry_reports (org_id);
CREATE INDEX club_inquiry_reports_host_idx ON club_inquiry_reports (host_org_id);
GRANT SELECT, INSERT, DELETE ON club_inquiry_reports TO app_rw;

CREATE TABLE club_inquiry_report_messages (
  report_id       uuid NOT NULL CONSTRAINT club_inquiry_report_messages_report_id_fkey
                    REFERENCES club_inquiry_reports (report_id) ON DELETE CASCADE,
  message_id      uuid NOT NULL,
  sender_side     text NOT NULL CONSTRAINT club_inquiry_report_messages_sender_side_chk CHECK (sender_side IN ('company','host')),
  sender_user_id  uuid CONSTRAINT club_inquiry_report_messages_sender_user_id_fkey REFERENCES users (id),
  body            text NOT NULL CONSTRAINT club_inquiry_report_messages_body_chk CHECK (char_length(body) BETWEEN 1 AND 2000),
  sent_at         timestamptz NOT NULL,
  PRIMARY KEY (report_id, message_id)
);
CREATE INDEX club_inquiry_report_messages_sender_idx ON club_inquiry_report_messages (sender_user_id) WHERE sender_user_id IS NOT NULL;
GRANT SELECT, INSERT, DELETE ON club_inquiry_report_messages TO app_rw;
COMMIT;
