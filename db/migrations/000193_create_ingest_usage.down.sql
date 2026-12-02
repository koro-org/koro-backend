-- 000193_create_ingest_usage.down.sql (BE-231).
-- DATA LOSS: the usage ledger (the months' spend and calls of the ingest
-- providers). No personal data.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE ingest_usage;
COMMIT;
