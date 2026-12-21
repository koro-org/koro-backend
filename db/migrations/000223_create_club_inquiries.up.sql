-- 000223_create_club_inquiries.up.sql (BE-289; design
-- sirket-takvim-takip-2026-12-21 §5.3, §7-10; 02 §14 doc patch). A company's
-- inquiry ("iş birliği talebi") to a club or a university, and the messages
-- the two organizations exchange about it. The feature is behind
-- MESSAGING_CLUB_INQUIRIES_ENABLED (off by default); the tables, their KVKK
-- provider and their retention do not depend on it.
-- * club_inquiries: org_id is the company (bound to org kind 'company'),
--   host_org_id the club or university; with an event the host comes from the
--   event's row (06 H-38: the service copies it) and the title is kept as a
--   snapshot, which keeps the inquiry of a deleted event out of the club-level
--   uniqueness (as pipeline_items). sent → seen (the host opened it) →
--   accepted | declined; the company withdraws, the job expires after 30 days.
--   One open inquiry (sent, seen, accepted) per company and event, one per
--   company and host without an event. 06 H-37: one complete CHECK per status.
-- * company_unanswered counts the company's messages since the host's last
--   answer or message (the service caps it); company_unread and host_unread
--   are the messages a side has not opened yet (one count per organization,
--   never per person).
-- * The sides see each other under the organization's name only. The user
--   references serve the audit, the notices and the KVKK provider; they are
--   cleared with the user's erasure.
-- * club_inquiry_messages: immutable but for that erasure (column UPDATE
--   grant), which deletes the messages a host's member wrote; they go with
--   their inquiry (CASCADE).
-- * Retention (club_inquiry_closed, seeded unapproved, T-35): 12 months after
--   the last activity (the closing of a closed inquiry, the last message of an
--   accepted one).
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE TABLE club_inquiries (
  id                    uuid PRIMARY KEY DEFAULT uuidv7(),
  org_id                uuid NOT NULL,
  org_kind              text NOT NULL DEFAULT 'company' CONSTRAINT club_inquiries_org_kind_chk CHECK (org_kind = 'company'),
  host_org_id           uuid NOT NULL,
  host_org_kind         text NOT NULL CONSTRAINT club_inquiries_host_org_kind_chk CHECK (host_org_kind IN ('club','university')),
  event_id              uuid CONSTRAINT club_inquiries_event_id_fkey REFERENCES events (id) ON DELETE SET NULL,
  event_title_snapshot  text,
  topic                 text NOT NULL CONSTRAINT club_inquiries_topic_chk
                          CHECK (topic IN ('sponsorship','booth','speaker','collaboration','other')),
  subject               text NOT NULL CONSTRAINT club_inquiries_subject_chk CHECK (char_length(subject) BETWEEN 3 AND 120),
  status                text NOT NULL DEFAULT 'sent' CONSTRAINT club_inquiries_status_chk
                          CHECK (status IN ('sent','seen','accepted','declined','withdrawn','expired')),
  sender_user_id        uuid CONSTRAINT club_inquiries_sender_user_id_fkey REFERENCES users (id) ON DELETE SET NULL,
  responded_by_user_id  uuid CONSTRAINT club_inquiries_responded_by_user_id_fkey REFERENCES users (id) ON DELETE SET NULL,
  responded_at          timestamptz,
  closed_at             timestamptz,
  expires_at            timestamptz NOT NULL,
  company_unanswered    integer NOT NULL DEFAULT 0 CONSTRAINT club_inquiries_company_unanswered_chk CHECK (company_unanswered >= 0),
  company_unread        integer NOT NULL DEFAULT 0 CONSTRAINT club_inquiries_company_unread_chk CHECK (company_unread >= 0),
  host_unread           integer NOT NULL DEFAULT 0 CONSTRAINT club_inquiries_host_unread_chk CHECK (host_unread >= 0),
  last_activity_at      timestamptz NOT NULL,
  created_at            timestamptz NOT NULL DEFAULT now(),
  updated_at            timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT club_inquiries_org_id_org_kind_fkey FOREIGN KEY (org_id, org_kind) REFERENCES organizations (id, kind),
  CONSTRAINT club_inquiries_host_org_id_host_org_kind_fkey FOREIGN KEY (host_org_id, host_org_kind) REFERENCES organizations (id, kind),
  CONSTRAINT club_inquiries_snapshot_chk CHECK (event_id IS NULL OR event_title_snapshot IS NOT NULL),
  CONSTRAINT club_inquiries_waiting_chk CHECK (status NOT IN ('sent','seen')
    OR (responded_at IS NULL AND responded_by_user_id IS NULL AND closed_at IS NULL)),
  CONSTRAINT club_inquiries_accepted_chk CHECK (status <> 'accepted' OR (responded_at IS NOT NULL AND closed_at IS NULL)),
  CONSTRAINT club_inquiries_declined_chk CHECK (status <> 'declined' OR (responded_at IS NOT NULL AND closed_at IS NOT NULL)),
  CONSTRAINT club_inquiries_ended_chk CHECK (status NOT IN ('withdrawn','expired')
    OR (responded_at IS NULL AND responded_by_user_id IS NULL AND closed_at IS NOT NULL))
);
CREATE UNIQUE INDEX club_inquiries_open_event_uq ON club_inquiries (org_id, event_id)
  WHERE event_id IS NOT NULL AND status IN ('sent','seen','accepted');
CREATE UNIQUE INDEX club_inquiries_open_host_uq ON club_inquiries (org_id, host_org_id)
  WHERE event_id IS NULL AND event_title_snapshot IS NULL AND status IN ('sent','seen','accepted');
CREATE INDEX club_inquiries_org_idx          ON club_inquiries (org_id, last_activity_at DESC, id DESC);
CREATE INDEX club_inquiries_host_idx         ON club_inquiries (host_org_id, last_activity_at DESC, id DESC);
CREATE INDEX club_inquiries_day_idx          ON club_inquiries (org_id, created_at);
CREATE INDEX club_inquiries_expiry_idx       ON club_inquiries (expires_at) WHERE status IN ('sent','seen');
CREATE INDEX club_inquiries_activity_idx     ON club_inquiries (last_activity_at);
CREATE INDEX club_inquiries_event_idx        ON club_inquiries (event_id) WHERE event_id IS NOT NULL;
CREATE INDEX club_inquiries_sender_idx       ON club_inquiries (sender_user_id) WHERE sender_user_id IS NOT NULL;
CREATE INDEX club_inquiries_responded_by_idx ON club_inquiries (responded_by_user_id) WHERE responded_by_user_id IS NOT NULL;
CREATE TRIGGER club_inquiries_touch_updated_at BEFORE UPDATE ON club_inquiries
  FOR EACH ROW EXECUTE FUNCTION public.koro_touch_updated_at();
GRANT SELECT, INSERT, UPDATE, DELETE ON club_inquiries TO app_rw;

CREATE TABLE club_inquiry_messages (
  id              uuid PRIMARY KEY DEFAULT uuidv7(),
  inquiry_id      uuid NOT NULL CONSTRAINT club_inquiry_messages_inquiry_id_fkey REFERENCES club_inquiries (id) ON DELETE CASCADE,
  sender_side     text NOT NULL CONSTRAINT club_inquiry_messages_sender_side_chk CHECK (sender_side IN ('company','host')),
  sender_user_id  uuid CONSTRAINT club_inquiry_messages_sender_user_id_fkey REFERENCES users (id) ON DELETE SET NULL,
  body            text NOT NULL CONSTRAINT club_inquiry_messages_body_chk CHECK (char_length(body) BETWEEN 1 AND 2000),
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX club_inquiry_messages_inquiry_idx ON club_inquiry_messages (inquiry_id, id DESC);
CREATE INDEX club_inquiry_messages_sender_idx  ON club_inquiry_messages (sender_user_id) WHERE sender_user_id IS NOT NULL;
GRANT SELECT, INSERT, DELETE ON club_inquiry_messages TO app_rw;
GRANT UPDATE (sender_user_id) ON club_inquiry_messages TO app_rw;

-- The retention of the inquiries (02 §24.2 doc patch; messaging's sweeper).
INSERT INTO public.retention_policies (code, owner_module, target, retention, anchor, method, legal_basis, enabled, description_tr) VALUES
  ('club_inquiry_closed', 'messaging', 'club_inquiries', '12 months', 'closed_at', 'hard_delete', 'Uyuşmazlık; veri minimizasyonu', true,
   'Şirketin kulüp ya da üniversiteye gönderdiği iş birliği talepleri mesajlarıyla kapanıştan, açık kaldıysa son mesajdan 12 ay sonra silinir.')
ON CONFLICT (code) DO NOTHING;
COMMIT;
