-- 000205_index_orders_placed.up.sql (BE-255). The admin list reads the
-- orders of every org, newest first (orders ListOrders: ORDER BY placed_at
-- DESC, id DESC, keyset on both); orders_org_idx starts with org_id, so
-- without this index every page scanned and sorted the whole table.
-- Live table: one statement, CONCURRENTLY, no BEGIN (05 §7.2).
CREATE INDEX CONCURRENTLY IF NOT EXISTS orders_placed_idx
  ON orders (placed_at DESC, id DESC);
