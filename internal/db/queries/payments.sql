-- name: CreatePayment :one
INSERT INTO payments (
    order_id,
    provider,
    channel,
    status,
    provider_payload,
    intent_token,
    redirect_url,
    amount,
    created_at,
    updated_at,
    expires_at,
    tenant_id
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now(), $9, $10)
RETURNING id, order_id, provider, status, provider_payload, created_at, updated_at, channel, intent_token, redirect_url, amount,
          expires_at, tenant_id;

-- name: UpdatePaymentStatus :exec
UPDATE payments
SET status = $2,
    provider_payload = $3,
    updated_at = now()
WHERE id = $1;

-- name: GetLatestPaymentByOrder :one
SELECT id, order_id, provider, status, provider_payload, created_at, updated_at, channel, intent_token, redirect_url, amount,
       expires_at, tenant_id
FROM payments
WHERE order_id = $1
ORDER BY created_at DESC
LIMIT 1;

-- Tenant-scoped, locking variant of GetLatestPaymentByOrder. Taken after the
-- order's reservations and before the order row (global lock order).
-- name: GetLatestPaymentByOrderForTenant :one
SELECT id, order_id, provider, status, provider_payload, created_at, updated_at, channel, intent_token, redirect_url, amount,
       expires_at, tenant_id
FROM payments
WHERE tenant_id = sqlc.arg(tenant_id)
  AND order_id = sqlc.arg(order_id)
ORDER BY created_at DESC
LIMIT 1
FOR UPDATE;

-- name: ExpirePendingPaymentsByOrder :exec
UPDATE payments
SET status = 'EXPIRED',
    updated_at = now()
WHERE tenant_id = sqlc.arg(tenant_id)
  AND order_id = sqlc.arg(order_id)
  AND status = 'PENDING';

-- name: InsertPaymentEvent :exec
INSERT INTO payment_events (payment_id, status, payload)
VALUES ($1, $2, $3);
