-- 000220_audit_events_retention_10_years.up.sql (BE-278; 02 §2.1 "İmha",
-- §24.2). The audit log (who did what, and when) is kept 10 years instead of
-- the 2 years seeded by 000090. The legal basis is a proposal: the row stays
-- unapproved, so kvkk.retention_sweep only counts until the lawyer signs
-- (T-35).
--   1. The policy row. Only the row as seeded changes: one that is legally
--      approved, or that an admin has edited (updated_by; the KVKK screen
--      always sets it, whatever period it leaves), is left alone and is
--      changed on that screen. updated_by is needed besides the period:
--      PostgreSQL compares intervals by 30-day months, so an edited
--      '720 days' equals '2 years'. Method, anchor and text stay.
--   2. audit_purge_until: the period it falls back to when the policy row is
--      missing follows the seed (2 → 10 years). Nothing else of 000008
--      changes; CREATE OR REPLACE keeps its owner and grants.
-- audit_daily_roots keeps its 10 years (audit_roots): 000121 lets a root go
-- only after its rows and while a later root can start the verification, so
-- no root goes before the rows it proves.
-- The operational records next to the log keep their own, shorter periods
-- (sessions, role_history, privileged_action_history, moderation_action,
-- event_export_log): who did what in them is in audit_events as well.
-- Compatible with the previous image (ADR-0008): it reads the period from
-- the row and calls the function with the same signature.
BEGIN;
SET LOCAL lock_timeout = '5s';
UPDATE public.retention_policies SET retention = interval '10 years'
 WHERE code = 'audit_events' AND retention = interval '2 years' AND NOT legal_approved AND updated_by IS NULL;
UPDATE public.retention_policies
   SET legal_basis = 'Hesap verebilirlik ve uyuşmazlıkta ispat (öneri: TBK m.146, 10 yıllık genel zamanaşımı); hukukçu onayı bekler'
 WHERE code = 'audit_events' AND retention = interval '10 years' AND NOT legal_approved AND updated_by IS NULL;
CREATE OR REPLACE FUNCTION public.audit_purge_until(p_day date) RETURNS bigint
  LANGUAGE plpgsql SECURITY DEFINER
  SET search_path = pg_catalog, public
  AS $$
DECLARE
  v_retention interval;
  v_last_seq  bigint;
  v_deleted   bigint;
BEGIN
  IF p_day IS NULL THEN
    RAISE EXCEPTION 'audit_purge_until: day is required' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF to_regclass('public.retention_policies') IS NOT NULL THEN
    EXECUTE 'SELECT retention FROM public.retention_policies WHERE code = $1'
      INTO v_retention USING 'audit_events';
  END IF;
  v_retention := coalesce(v_retention, interval '10 years');
  IF p_day >= ((now() AT TIME ZONE 'Europe/Istanbul')::date - v_retention)::date THEN
    RAISE EXCEPTION 'audit_purge_until: % is inside the retention window (%)', p_day, v_retention
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  SELECT last_chain_seq INTO v_last_seq FROM public.audit_daily_roots WHERE day = p_day;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'audit_purge_until: no daily root for %', p_day
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  PERFORM set_config('koro.audit_purge', 'on', true);
  DELETE FROM public.audit_events WHERE chain_seq <= v_last_seq;
  GET DIAGNOSTICS v_deleted = ROW_COUNT;
  PERFORM set_config('koro.audit_purge', 'off', true);
  RETURN v_deleted;
END $$;
COMMIT;
