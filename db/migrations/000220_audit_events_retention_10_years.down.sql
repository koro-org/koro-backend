-- 000220_audit_events_retention_10_years.down.sql
-- Back to the 2 years of 000090 and to the function of 000008. A row that is
-- legally approved or edited by an admin stays (decide by hand). Nothing is
-- deleted here, and the sweep deletes nothing while the row is unapproved.
BEGIN;
SET LOCAL lock_timeout = '5s';
UPDATE public.retention_policies SET retention = interval '2 years', legal_basis = 'Teknik rapor §8.3; hukukçu'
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
  v_retention := coalesce(v_retention, interval '2 years');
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
