-- name: GetOrderStatus :one
SELECT status FROM orders WHERE id = $1;

-- pgx.ErrNoRows means the transition is not allowed. The ::order_status casts
-- are required: without them Postgres infers the parameter as text from the IN
-- lists and rejects the SET (SQLSTATE 42804).
-- name: UpdateOrderStatusIfAllowed :one
UPDATE orders
SET status = sqlc.arg(status)::order_status,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND (
        (status = 'PENDING_PAYMENT' AND sqlc.arg(status)::order_status IN ('PAID', 'CANCELLED')) OR
        (status = 'PAID' AND sqlc.arg(status)::order_status IN ('PACKED', 'CANCELLED')) OR
        (status = 'PACKED' AND sqlc.arg(status)::order_status = 'SHIPPED') OR
        (status = 'SHIPPED' AND sqlc.arg(status)::order_status = 'OUT_FOR_DELIVERY') OR
        (status = 'OUT_FOR_DELIVERY' AND sqlc.arg(status)::order_status = 'DELIVERED')
      )
RETURNING id;

-- Tenant-scoped variant of UpdateOrderStatusIfAllowed (same transition
-- predicate). pgx.ErrNoRows means the transition is not allowed. The explicit
-- ::order_status casts are required: without them Postgres infers the
-- parameter as text from the IN lists and rejects the SET (SQLSTATE 42804).
-- name: UpdateOrderStatusIfAllowedForTenant :one
UPDATE orders
SET status = sqlc.arg(status)::order_status,
    updated_at = now()
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND (
        (status = 'PENDING_PAYMENT' AND sqlc.arg(status)::order_status IN ('PAID', 'CANCELLED')) OR
        (status = 'PAID' AND sqlc.arg(status)::order_status IN ('PACKED', 'CANCELLED')) OR
        (status = 'PACKED' AND sqlc.arg(status)::order_status = 'SHIPPED') OR
        (status = 'SHIPPED' AND sqlc.arg(status)::order_status = 'OUT_FOR_DELIVERY') OR
        (status = 'OUT_FOR_DELIVERY' AND sqlc.arg(status)::order_status = 'DELIVERED')
      )
RETURNING id;

-- Cancels an order only while it is still PENDING_PAYMENT. Used by the expiry
-- paths (CreateIntent guard, checkout sweep), which must never cancel a PAID
-- order. pgx.ErrNoRows means the order is not cancellable: skip it.
-- name: CancelPendingOrderForTenant :one
UPDATE orders
SET status = 'CANCELLED'::order_status,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND status = 'PENDING_PAYMENT'
RETURNING id;
