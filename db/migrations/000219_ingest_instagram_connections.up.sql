-- 000219_ingest_instagram_connections.up.sql (BE-226; R-006 docs/research/
-- sosyal-medya-toplama-2026-11-20.md §4.9, user decisions Q-72, Q-74). A club
-- connects its own Instagram account (Instagram API with Instagram Login,
-- scope instagram_business_basic): its posts are read with the club's consent.
-- * ingest_sources.adapter instagram_graph, a placeholder until now, is the
--   connected account: a social source of a club, read through its connection.
--   paused_reason admits connected (the account's public source, while the
--   club's connection reads it) and disconnected (the connection ended, or the
--   public source of an account whose connection ended: nothing starts again by
--   itself).
-- * ingest_instagram_connections: one row per connected source. The access
--   token is sealed (envelope, bound to the account's ID) and is there only
--   while the connection is active: ending it, whoever ends it, deletes the
--   token in the same statement. A club has at most one active connection and
--   an account is connected to at most one club. An ended row keeps the
--   account's IDs, so that Meta's data deletion request, which follows the
--   removal of the app, still finds what was read; ingest.purge_expired deletes
--   it with its source, the account's name and number with them, once no event of
--   it can be left (policy instagram_connection, 200 days). idle_since: the
--   source is not read (an admin stopped it, the club is suspended, the collection
--   is off): its token is not renewed and the connection ends after two weeks. told_at: the club's
--   admins were told that the connection broke.
-- * ingest_instagram_states: a connect attempt under way, one use, ten minutes.
--   The key is the SHA-256 of the state with the session, the user and the club
--   it was given to: nothing in the row says whose it is.
-- * ingest_instagram_withdrawals: an account whose connection ended is not read
--   from its public page by itself either, also when that page becomes a source
--   later (the official list, an import): its name's HMAC under the blind index
--   key, never the name. final: its owner had its data deleted; only a new consent
--   lifts it, else a platform admin who enables the page does too.
-- * ingest_instagram_deletions: Meta's data deletion requests, stored before
--   anything is deleted so that a failure is tried again: the account's number
--   until it is done, then the confirmation code alone.
-- The table holds a few hundred sources: the CHECKs are validated at once.
BEGIN;
SET LOCAL lock_timeout = '5s';

-- koro:allow-destructive the placeholder sources an admin could add by hand: never enabled, never read (BE-226)
DELETE FROM ingest_sources WHERE adapter = 'instagram_graph';
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN (
    'admin','failures','claimed','robots','content_mismatch','optout','match_review','connected','disconnected')),
  DROP CONSTRAINT ingest_sources_social_adapter_chk,
  ADD CONSTRAINT ingest_sources_social_adapter_chk CHECK (kind <> 'social' OR adapter IN (
    'instagram_public','instagram_graph','x_public','facebook_public','facebook_events','tiktok_public',
    'linkedin_public')),
  ADD CONSTRAINT ingest_sources_instagram_graph_chk CHECK (
    adapter <> 'instagram_graph' OR (kind = 'social' AND platform_account_id IS NOT NULL));

CREATE TABLE ingest_instagram_connections (
  source_id        uuid PRIMARY KEY CONSTRAINT ingest_instagram_connections_source_id_fkey
                     REFERENCES ingest_sources (id) ON DELETE CASCADE,
  club_org_id      uuid NOT NULL CONSTRAINT ingest_instagram_connections_club_org_id_fkey REFERENCES clubs (org_id),
  account_id       text NOT NULL CONSTRAINT ingest_instagram_connections_account_id_chk CHECK (account_id ~ '^[0-9]{1,19}$'),
  scoped_id        text CONSTRAINT ingest_instagram_connections_scoped_id_chk CHECK (scoped_id ~ '^[0-9]{1,32}$'),
  username         text NOT NULL CONSTRAINT ingest_instagram_connections_username_chk CHECK (username ~ '^[a-z0-9._]{1,30}$'),
  status           text NOT NULL CONSTRAINT ingest_instagram_connections_status_chk CHECK (status IN ('active','ended')),
  ended_reason     text CONSTRAINT ingest_instagram_connections_ended_reason_chk CHECK (ended_reason IN (
                     'disconnected','optout','org_closed','deauthorized','refused','expired','claimed','idle','moved')),
  access_token_enc bytea CONSTRAINT ingest_instagram_connections_token_chk CHECK (
                     octet_length(access_token_enc) BETWEEN 1 AND 8192),
  token_expires_at timestamptz,
  token_renewed_at timestamptz,
  connected_at     timestamptz NOT NULL,
  idle_since       timestamptz,
  ended_at         timestamptz,
  told_at          timestamptz,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT ingest_instagram_connections_active_chk CHECK (
    status <> 'active' OR (access_token_enc IS NOT NULL AND token_expires_at IS NOT NULL AND token_renewed_at IS NOT NULL
      AND ended_at IS NULL AND ended_reason IS NULL AND told_at IS NULL)),
  CONSTRAINT ingest_instagram_connections_ended_chk CHECK (
    status <> 'ended' OR (access_token_enc IS NULL AND token_expires_at IS NULL AND token_renewed_at IS NULL
      AND idle_since IS NULL AND ended_at IS NOT NULL AND ended_reason IS NOT NULL))
);
CREATE UNIQUE INDEX ingest_instagram_connections_club_uq ON ingest_instagram_connections (club_org_id) WHERE status = 'active';
CREATE UNIQUE INDEX ingest_instagram_connections_account_uq ON ingest_instagram_connections (account_id) WHERE status = 'active';
CREATE INDEX ingest_instagram_connections_club_idx ON ingest_instagram_connections (club_org_id, connected_at DESC);
CREATE INDEX ingest_instagram_connections_account_idx ON ingest_instagram_connections (account_id);
CREATE INDEX ingest_instagram_connections_scoped_idx ON ingest_instagram_connections (scoped_id) WHERE scoped_id IS NOT NULL;
CREATE INDEX ingest_instagram_connections_ended_idx ON ingest_instagram_connections (ended_at) WHERE status = 'ended';
CREATE TRIGGER ingest_instagram_connections_touch_updated_at BEFORE UPDATE ON ingest_instagram_connections
  FOR EACH ROW EXECUTE FUNCTION public.koro_touch_updated_at();
GRANT SELECT, INSERT, UPDATE, DELETE ON ingest_instagram_connections TO app_rw;

CREATE TABLE ingest_instagram_states (
  state_hash bytea PRIMARY KEY CONSTRAINT ingest_instagram_states_state_hash_chk CHECK (octet_length(state_hash) = 32),
  expires_at timestamptz NOT NULL
);
CREATE INDEX ingest_instagram_states_expires_idx ON ingest_instagram_states (expires_at);
GRANT SELECT, INSERT, DELETE ON ingest_instagram_states TO app_rw;

CREATE TABLE ingest_instagram_withdrawals (
  account_key bytea PRIMARY KEY CONSTRAINT ingest_instagram_withdrawals_account_key_chk CHECK (octet_length(account_key) = 32),
  final       boolean NOT NULL DEFAULT false,
  created_at  timestamptz NOT NULL DEFAULT now()
);
GRANT SELECT, INSERT, UPDATE, DELETE ON ingest_instagram_withdrawals TO app_rw;

CREATE TABLE ingest_instagram_deletions (
  code        text PRIMARY KEY CONSTRAINT ingest_instagram_deletions_code_chk CHECK (code ~ '^[0-9a-f]{32}$'),
  account_id  text CONSTRAINT ingest_instagram_deletions_account_id_chk CHECK (account_id ~ '^[0-9]{1,32}$'),
  signed_at   timestamptz NOT NULL,
  received_at timestamptz NOT NULL,
  done_at     timestamptz,
  CONSTRAINT ingest_instagram_deletions_pending_chk CHECK (done_at IS NOT NULL OR account_id IS NOT NULL),
  CONSTRAINT ingest_instagram_deletions_done_chk CHECK (done_at IS NULL OR account_id IS NULL)
);
CREATE INDEX ingest_instagram_deletions_pending_idx ON ingest_instagram_deletions (received_at) WHERE done_at IS NULL;
CREATE INDEX ingest_instagram_deletions_done_idx ON ingest_instagram_deletions (done_at) WHERE done_at IS NOT NULL;
GRANT SELECT, INSERT, UPDATE, DELETE ON ingest_instagram_deletions TO app_rw;

INSERT INTO public.retention_policies (code, owner_module, target, retention, anchor, method, legal_basis, enabled, description_tr) VALUES
  ('instagram_connection', 'ingest', 'ingest_instagram_connections, ingest_instagram_deletions', '200 days', 'ended_at', 'hard_delete', 'Kulübün onayı; veri silme isteğinin karşılanması (KVKK md. 7)', true,
   'Biten Instagram bağlantısı (belirteci bittiği anda silinmiş), kaynağı ve tamamlanan veri silme isteklerinin onay kodu, bitişten 200 gün sonra silinir.')
ON CONFLICT (code) DO NOTHING;

COMMIT;
