-- 000222_create_pipeline.up.sql (BE-286; design sirket-takvim-takip-2026-12-21
-- §4, user defaults K1–K11 of 2026-12-21; 02 §25 doc patch). A company's
-- follow-up records ("takip kaydı") of club and university events and of the
-- clubs themselves: stage, assignee, next step, notes and the user-facing
-- history. The company's internal record: no other org reads it.
-- * pipeline_items: org_id is the company (bound to org kind 'company'); the
--   counterpart (host_org_id, a club or university) comes from the event's row
--   when there is an event (06 H-38: the service copies it). One record per
--   event per company; one event-less record per counterpart. A deleted event
--   leaves event_id NULL and its snapshot (title, start): the snapshot keeps
--   such a record out of the club-level uniqueness. 06 H-37: one complete
--   CHECK per state. updated_at is the ETag (04 §1.13) and moves only when an
--   editable column changes: the touch trigger's WHEN leaves last_activity_at
--   out, so a note does not stale an open edit.
-- * pipeline_notes: immutable (no UPDATE for app_rw; a correction is a new
--   note), 1-2000 characters; the author's KVKK erasure deletes them.
-- * pipeline_activities: the history the company reads (codes and IDs only,
--   never free text); immutable but for the KVKK erasure, which clears the
--   user references (column UPDATE grant). The kinds of the later slices are
--   listed already (BE-288: Koro's own events; slice 3: the inquiries).
-- * Every write is audited too (audit_events: codes only, 10 years); the
--   history goes with its record.
-- * Retention (design §4.5, K8; seeded unapproved, T-35): a closed record 24
--   months after closed_at (pipeline_item_closed), an open one 24 months after
--   its last activity (pipeline_item_stale; anchor last_seen_at stands for
--   last_activity_at, the CHECK of 000121 has no such anchor); notes and
--   history with it (CASCADE).
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE TABLE pipeline_items (
  id                       uuid PRIMARY KEY DEFAULT uuidv7(),
  org_id                   uuid NOT NULL,
  org_kind                 text NOT NULL DEFAULT 'company' CONSTRAINT pipeline_items_org_kind_chk CHECK (org_kind = 'company'),
  host_org_id              uuid NOT NULL,
  host_org_kind            text NOT NULL CONSTRAINT pipeline_items_host_org_kind_chk CHECK (host_org_kind IN ('club','university')),
  event_id                 uuid CONSTRAINT pipeline_items_event_id_fkey REFERENCES events (id) ON DELETE SET NULL,
  event_title_snapshot     text,
  event_starts_at_snapshot timestamptz,
  stage                    text NOT NULL DEFAULT 'interested'
                             CONSTRAINT pipeline_items_stage_chk CHECK (stage IN ('interested','contacted','negotiating','won','lost')),
  lost_reason              text CONSTRAINT pipeline_items_lost_reason_value_chk
                             CHECK (lost_reason IN ('budget','timing','no_response','club_declined','audience_mismatch','other')),
  closed_at                timestamptz,
  assignee_user_id         uuid CONSTRAINT pipeline_items_assignee_user_id_fkey REFERENCES users (id) ON DELETE SET NULL,
  next_step                text CONSTRAINT pipeline_items_next_step_chk CHECK (char_length(next_step) BETWEEN 1 AND 200),
  next_step_on             date,
  created_by               uuid CONSTRAINT pipeline_items_created_by_fkey REFERENCES users (id) ON DELETE SET NULL,
  last_activity_at         timestamptz NOT NULL DEFAULT now(),
  created_at               timestamptz NOT NULL DEFAULT now(),
  updated_at               timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT pipeline_items_org_id_org_kind_fkey FOREIGN KEY (org_id, org_kind) REFERENCES organizations (id, kind),
  CONSTRAINT pipeline_items_host_org_id_host_org_kind_fkey FOREIGN KEY (host_org_id, host_org_kind) REFERENCES organizations (id, kind),
  CONSTRAINT pipeline_items_open_chk CHECK (stage IN ('won','lost') OR closed_at IS NULL),
  CONSTRAINT pipeline_items_closed_chk CHECK (stage NOT IN ('won','lost') OR closed_at IS NOT NULL),
  CONSTRAINT pipeline_items_lost_reason_chk CHECK (lost_reason IS NULL OR stage = 'lost'),
  CONSTRAINT pipeline_items_snapshot_chk CHECK (event_id IS NULL OR event_title_snapshot IS NOT NULL)
);
CREATE UNIQUE INDEX pipeline_items_event_uq ON pipeline_items (org_id, event_id) WHERE event_id IS NOT NULL;
CREATE UNIQUE INDEX pipeline_items_host_uq ON pipeline_items (org_id, host_org_id)
  WHERE event_id IS NULL AND event_title_snapshot IS NULL;
CREATE INDEX pipeline_items_board_idx      ON pipeline_items (org_id, stage, last_activity_at DESC, id DESC);
CREATE INDEX pipeline_items_activity_idx   ON pipeline_items (org_id, last_activity_at DESC, id DESC);
CREATE INDEX pipeline_items_due_idx        ON pipeline_items (org_id, next_step_on) WHERE closed_at IS NULL AND next_step_on IS NOT NULL;
CREATE INDEX pipeline_items_assignee_idx   ON pipeline_items (assignee_user_id) WHERE assignee_user_id IS NOT NULL;
CREATE INDEX pipeline_items_event_idx      ON pipeline_items (event_id) WHERE event_id IS NOT NULL;
CREATE INDEX pipeline_items_host_idx       ON pipeline_items (host_org_id);
CREATE INDEX pipeline_items_created_by_idx ON pipeline_items (created_by) WHERE created_by IS NOT NULL;
CREATE INDEX pipeline_items_closed_idx     ON pipeline_items (closed_at) WHERE closed_at IS NOT NULL;
CREATE INDEX pipeline_items_stale_idx      ON pipeline_items (last_activity_at) WHERE closed_at IS NULL;
CREATE TRIGGER pipeline_items_touch_updated_at BEFORE UPDATE ON pipeline_items FOR EACH ROW
  WHEN ((OLD.stage, OLD.lost_reason, OLD.closed_at, OLD.assignee_user_id, OLD.next_step, OLD.next_step_on, OLD.event_id,
         OLD.event_title_snapshot, OLD.event_starts_at_snapshot, OLD.created_by)
        IS DISTINCT FROM
        (NEW.stage, NEW.lost_reason, NEW.closed_at, NEW.assignee_user_id, NEW.next_step, NEW.next_step_on, NEW.event_id,
         NEW.event_title_snapshot, NEW.event_starts_at_snapshot, NEW.created_by))
  EXECUTE FUNCTION public.koro_touch_updated_at();
GRANT SELECT, INSERT, UPDATE, DELETE ON pipeline_items TO app_rw;

CREATE TABLE pipeline_notes (
  id              uuid PRIMARY KEY DEFAULT uuidv7(),
  item_id         uuid NOT NULL CONSTRAINT pipeline_notes_item_id_fkey REFERENCES pipeline_items (id) ON DELETE CASCADE,
  org_id          uuid NOT NULL,
  author_user_id  uuid CONSTRAINT pipeline_notes_author_user_id_fkey REFERENCES users (id) ON DELETE SET NULL,
  kind            text NOT NULL CONSTRAINT pipeline_notes_kind_chk CHECK (kind IN ('note','call','email','meeting')),
  body            text NOT NULL CONSTRAINT pipeline_notes_body_chk CHECK (char_length(body) BETWEEN 1 AND 2000),
  occurred_on     date,
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX pipeline_notes_item_idx   ON pipeline_notes (item_id, created_at DESC, id DESC);
CREATE INDEX pipeline_notes_author_idx ON pipeline_notes (author_user_id) WHERE author_user_id IS NOT NULL;
GRANT SELECT, INSERT, DELETE ON pipeline_notes TO app_rw;

CREATE TABLE pipeline_activities (
  id             uuid PRIMARY KEY DEFAULT uuidv7(),
  item_id        uuid NOT NULL CONSTRAINT pipeline_activities_item_id_fkey REFERENCES pipeline_items (id) ON DELETE CASCADE,
  org_id         uuid NOT NULL,
  actor_user_id  uuid CONSTRAINT pipeline_activities_actor_user_id_fkey REFERENCES users (id) ON DELETE SET NULL,
  kind           text NOT NULL CONSTRAINT pipeline_activities_kind_chk CHECK (kind IN (
                   'created','stage_changed','reopened','assigned','unassigned','next_step_set',
                   'note_added','note_deleted','order_placed','order_cancelled',
                   'event_cancelled','event_rescheduled','assignee_left',
                   'inquiry_sent','inquiry_answered')),
  from_value     text CONSTRAINT pipeline_activities_from_value_chk CHECK (char_length(from_value) <= 40),
  to_value       text CONSTRAINT pipeline_activities_to_value_chk CHECK (char_length(to_value) <= 40),
  ref_id         uuid,
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX pipeline_activities_item_idx  ON pipeline_activities (item_id, created_at DESC, id DESC);
CREATE INDEX pipeline_activities_actor_idx ON pipeline_activities (actor_user_id) WHERE actor_user_id IS NOT NULL;
CREATE INDEX pipeline_activities_ref_idx   ON pipeline_activities (ref_id) WHERE ref_id IS NOT NULL;
GRANT SELECT, INSERT, DELETE ON pipeline_activities TO app_rw;
GRANT UPDATE (actor_user_id, ref_id) ON pipeline_activities TO app_rw;

-- The retention of the records (02 §24.2 doc patch; pipeline's sweeper).
INSERT INTO public.retention_policies (code, owner_module, target, retention, anchor, method, legal_basis, enabled, description_tr) VALUES
  ('pipeline_item_closed', 'pipeline', 'pipeline_items', '24 months', 'closed_at', 'hard_delete', 'Ticari ilişki takibi; veri minimizasyonu', true,
   'Şirketin kapanmış (anlaşılan ya da vazgeçilen) takip kayıtları notları ve geçmişiyle kapanıştan 24 ay sonra silinir.'),
  ('pipeline_item_stale', 'pipeline', 'pipeline_items', '24 months', 'last_seen_at', 'hard_delete', 'Ticari ilişki takibi; veri minimizasyonu', true,
   'Şirketin açık takip kayıtları notları ve geçmişiyle son hareketten (last_activity_at) 24 ay sonra silinir.')
ON CONFLICT (code) DO NOTHING;
COMMIT;
