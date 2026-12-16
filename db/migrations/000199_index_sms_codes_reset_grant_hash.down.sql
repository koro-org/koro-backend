-- 000199_index_sms_codes_reset_grant_hash.down.sql (BE-240).
DROP INDEX CONCURRENTLY IF EXISTS sms_codes_reset_grant_hash_uq;
