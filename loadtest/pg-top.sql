-- loadtest/pg-top.sql (OPS-005, BE-301): the 25 most expensive statements of
-- the run, from pg_stat_statements (extension: loadtest/prep.sql). Read-only.
-- Run by the postgres superuser of the load test database after k6; the
-- output goes to the public job log, the job summary and the artifact.
--
-- Two parts, joined by queryid: a table that fits a screen (the select list
-- is cut, so that the filters of a list query show), then the whole text of
-- each statement on one line.
--
-- What may be printed: only SELECT / INSERT / UPDATE / DELETE / MERGE / WITH.
-- pg_stat_statements replaces the constants of these by $n, and the
-- application binds its values anyway. It keeps utility statements as they
-- were sent (ALTER ROLE … PASSWORD '…'), so their text never leaves the
-- database. A quoted literal is masked on top of that: under heavy eviction
-- a text can be stored before its constants are replaced.
\set ON_ERROR_STOP on
\pset pager off

CREATE TEMP TABLE lt_top AS
SELECT row_number() OVER (ORDER BY s.total_exec_time DESC, s.queryid) AS n, s.queryid, r.rolname AS role,
       s.total_exec_time, s.calls, s.mean_exec_time, s.max_exec_time, s.rows, s.shared_blks_hit + s.shared_blks_read AS blks,
       CASE WHEN s.query ~* '^\s*(select|insert|update|delete|merge|with)\M'
            THEN regexp_replace(regexp_replace(s.query, '''([^'']|'''')*''', '''***''', 'g'), '\s+', ' ', 'g')
            ELSE '(utility statement: text not printed)' END AS query
FROM pg_stat_statements s
LEFT JOIN pg_roles r ON r.oid = s.userid
WHERE s.dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
ORDER BY s.total_exec_time DESC, s.queryid
LIMIT 25;

SELECT round(total_exec_time::numeric) AS total_ms, calls, round(mean_exec_time::numeric, 2) AS mean_ms,
       round(max_exec_time::numeric, 1) AS max_ms, rows, round(blks::numeric / greatest(calls, 1)) AS blks_per_call,
       role, queryid, left(regexp_replace(query, '^SELECT .*? FROM ', 'SELECT … FROM '), 150) AS query
FROM lt_top ORDER BY n;

\pset format unaligned
\pset tuples_only on
\qecho Full text by queryid:
SELECT format('[%s] %s', queryid, query) FROM lt_top ORDER BY n;
