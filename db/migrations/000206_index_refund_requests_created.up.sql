-- 000206_index_refund_requests_created.up.sql (BE-255). The admin list reads
-- the refund requests of every org, oldest first (payments
-- ListRefundRequests with Oldest: ORDER BY created_at, id, keyset on both);
-- refund_requests_pending_idx holds the waiting ones only, so the list
-- without a filter or of decided requests scanned and sorted the whole table.
-- Live table: one statement, CONCURRENTLY, no BEGIN (05 §7.2).
CREATE INDEX CONCURRENTLY IF NOT EXISTS refund_requests_created_idx
  ON refund_requests (created_at, id);
