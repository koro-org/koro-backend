-- Only an explicit cancellation of a published event may be distinguished
-- on the public detail route. Older withdrawals have no such evidence.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_hidden_reason_chk,
  ADD CONSTRAINT imported_events_hidden_reason_chk CHECK (hidden_reason IN ('admin','removal_request','source_withdrawn','source_cancelled'));
COMMIT;
