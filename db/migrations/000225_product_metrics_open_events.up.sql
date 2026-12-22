-- 000225_product_metrics_open_events.up.sql (BE-296; SR §6, KVKK md. 6).
-- koro_metrics_period reads the registrations of open events only: events
-- that are not of a sensitive category and not of a sensitive club, the two
-- conditions of analytics.event_participation_monthly (000121) and of the
-- platform panel (events.EventStats), in every metric and any period.
-- Definitions that change (the others are those of 000172):
--   engaged_verified_students  a check-in at, or an application to, an open
--       event is an interaction; an accepted contact request is one as before.
--   event_attendance_rate  of the open events of the period that use
--       check-in.
--   targeted_post_engagement_rate  a registration for the shared event
--       counts as engagement when that event is open; the reached pairs and
--       the opened notifications are those of 000172.
-- Nothing is stored: the function is read live, also for past periods
-- (analytics.product_metrics_monthly), so a trend has no break in it.
-- product_metrics_daily holds stock metrics, which read no registration.
-- CREATE OR REPLACE keeps the owner, the grants and the views on it.
-- Compatible with the previous image (ADR-0008): same signature, same rows.
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE OR REPLACE FUNCTION public.koro_metrics_period(p_from timestamptz, p_to timestamptz)
  RETURNS TABLE (metric text, unit text, numerator bigint, denominator bigint, value numeric, suppressed boolean)
  LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
  WITH open_events AS NOT MATERIALIZED (
    -- Every event_registrations row below is read through this set.
    SELECT e.id, e.status, e.starts_at, e.checkin_enabled, e.registration_mode
      FROM public.events e LEFT JOIN public.clubs c ON c.org_id = e.org_id
     WHERE NOT e.is_sensitive_category AND NOT coalesce(c.is_sensitive, false)
  ), interactions AS (
    SELECT r.user_id, r.checked_in_at AS at FROM public.event_registrations r JOIN open_events e ON e.id = r.event_id
     WHERE r.status = 'checked_in' AND r.checked_in_at >= p_from AND r.checked_in_at < p_to
    UNION ALL
    SELECT c.student_user_id, c.responded_at FROM public.contact_requests c
     WHERE c.status = 'accepted' AND c.responded_at >= p_from AND c.responded_at < p_to
    UNION ALL
    SELECT r.user_id, r.created_at FROM public.event_registrations r JOIN open_events e ON e.id = r.event_id
     WHERE e.registration_mode = 'manual' AND r.created_at >= p_from AND r.created_at < p_to
  ), engaged AS (
    SELECT count(DISTINCT i.user_id) AS n FROM interactions i WHERE public.koro_student_verified_at(i.user_id, i.at)
  ), attendance AS (
    SELECT count(*) FILTER (WHERE r.status = 'checked_in') AS n, count(*) AS d
      FROM public.event_registrations r JOIN open_events e ON e.id = r.event_id
     WHERE e.checkin_enabled AND e.status IN ('published','completed')
       AND e.starts_at >= p_from AND e.starts_at < p_to
       AND r.status IN ('confirmed','checked_in','no_show')
  ), contacts AS (
    SELECT count(*) FILTER (WHERE c.status = 'accepted') AS n, count(*) AS d
      FROM public.contact_requests c WHERE c.created_at >= p_from AND c.created_at < p_to
  ), dispatches AS (
    SELECT d.id, d.post_id, d.started_at FROM public.outreach_dispatches d
     WHERE d.sent_count IS NOT NULL AND d.started_at >= p_from AND d.started_at < p_to
  ), reached AS (
    -- notification_deliveries.dedupe_key of a dispatch is
    -- 'dispatch:<dispatch id>:<user id>:<channel>' (outreach dedupeKey).
    SELECT DISTINCT d.id AS dispatch_id, d.post_id, d.started_at, nd.user_id
      FROM public.notification_deliveries nd
      JOIN dispatches d ON nd.dedupe_key LIKE 'dispatch:%' AND split_part(nd.dedupe_key, ':', 2) = d.id::text
     WHERE nd.status IN ('sent','delivered') AND nd.user_id IS NOT NULL AND nd.created_at >= p_from
  ), engagement AS (
    SELECT count(*) FILTER (WHERE
             EXISTS (SELECT 1 FROM public.in_app_notifications n
                      WHERE n.user_id = x.user_id AND n.read_at IS NOT NULL AND n.data->>'dispatch_id' = x.dispatch_id::text)
             OR EXISTS (SELECT 1 FROM public.posts p JOIN open_events e ON e.id = p.event_id
                          JOIN public.event_registrations r ON r.event_id = e.id
                         WHERE p.id = x.post_id AND r.user_id = x.user_id AND r.created_at >= x.started_at)) AS n,
           count(*) AS d
      FROM reached x
  ), paid AS (
    SELECT count(DISTINCT o.org_id) AS companies, coalesce(sum(o.total_amount - o.refunded_amount), 0)::bigint AS amount
      FROM public.orders o WHERE o.paid_at >= p_from AND o.paid_at < p_to
  ), renewal AS (
    SELECT count(DISTINCT e.org_id) FILTER (WHERE EXISTS (
             SELECT 1 FROM public.entitlements x
              WHERE x.org_id = e.org_id AND x.id <> e.id AND x.source_type = 'order_line'
                AND x.status NOT IN ('pending','revoked') AND x.created_at > e.created_at
                AND x.valid_from >= e.valid_to - interval '30 days' AND x.valid_from < e.valid_to + interval '30 days')) AS n,
           count(DISTINCT e.org_id) AS d
      FROM public.entitlements e
     WHERE e.source_type = 'order_line' AND e.status NOT IN ('pending','revoked')
       AND e.valid_to >= p_from AND e.valid_to < p_to
  )
  SELECT m.metric, m.unit, m.numerator, m.denominator, m.value, m.suppressed
    FROM (VALUES
      (1, 'engaged_verified_students', 'count', (SELECT n FROM engaged), NULL::bigint, true, false),
      (2, 'event_attendance_rate', 'ratio', (SELECT n FROM attendance), (SELECT d FROM attendance), true, true),
      (3, 'contact_request_acceptance_rate', 'ratio', (SELECT n FROM contacts), (SELECT d FROM contacts), true, true),
      (4, 'targeted_post_engagement_rate', 'ratio', (SELECT n FROM engagement), (SELECT d FROM engagement), true, true),
      (5, 'paying_companies', 'count', (SELECT companies FROM paid), NULL::bigint, false, false),
      (6, 'revenue_per_paying_company', 'kurus', (SELECT amount FROM paid), (SELECT companies FROM paid), false, false),
      (7, 'package_renewal_rate', 'ratio', (SELECT n FROM renewal), (SELECT d FROM renewal), false, false)
    ) AS v(ord, code, unit, n, d, n_people, d_people)
    CROSS JOIN LATERAL public.koro_metric(v.code, v.unit, v.n, v.d, v.n_people, v.d_people) m
   ORDER BY v.ord $$;
COMMIT;
