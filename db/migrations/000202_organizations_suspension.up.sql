-- 000202_organizations_suspension.up.sql (BE-252; user decision Q-111). The
-- admins of a suspended org are told why (orgs.notify_suspension). The reason
-- of adminSuspendOrg is the staff's internal note and stays in the audit trail;
-- the text the org reads is written for it and kept here. The event never
-- carries it (01 §5.4), so the worker reads it here.
-- * suspended_at: when the platform suspended the org (adminSuspendOrg, or the
--   rejection of a company's new tax identifier). NULL for an org suspended
--   before this migration: its time is not known and it is not told again.
-- * suspension_reason: the staff's text for the org (3–500 characters,
--   trimmed); NULL when none was given, or when the tax identifier rejection
--   explains the suspension (companies.tax_id_rejection_reason).
-- * Both are cleared when the org is reactivated or closed. Neither is tied to
--   status in a CHECK: the previous release, still running during a rolling
--   deploy, reactivates and closes orgs without knowing the columns.
-- * KVKK: staff text about an org, not about a person; the API tells the staff
--   not to write personal data in it. organizations keeps its class.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE organizations
  ADD COLUMN suspended_at timestamptz,
  ADD COLUMN suspension_reason text;
ALTER TABLE organizations
  ADD CONSTRAINT organizations_suspension_reason_chk CHECK (
    suspension_reason IS NULL OR char_length(suspension_reason) BETWEEN 3 AND 500),
  ADD CONSTRAINT organizations_suspension_reason_at_chk CHECK (
    suspension_reason IS NULL OR suspended_at IS NOT NULL);
COMMIT;
