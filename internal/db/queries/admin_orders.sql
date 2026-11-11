-- Admin order and voucher management queries. These power the admin dashboard
-- list/detail views, which need cross-user visibility that the customer-facing
-- order queries deliberately do not provide.

-- name: AdminCountOrders :one
SELECT COUNT(*)
FROM orders o
LEFT JOIN users u ON u.id = o.user_id
WHERE o.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(status)::order_status IS NULL OR o.status = sqlc.arg(status)::order_status)
  AND (sqlc.narg(search)::text IS NULL
       OR o.order_number ILIKE '%' || sqlc.arg(search)::text || '%'
       OR u.email ILIKE '%' || sqlc.arg(search)::text || '%'
       OR u.name ILIKE '%' || sqlc.arg(search)::text || '%')
  AND (sqlc.narg(start_at)::timestamptz IS NULL OR o.created_at >= sqlc.arg(start_at)::timestamptz)
  AND (sqlc.narg(end_at)::timestamptz IS NULL OR o.created_at < sqlc.arg(end_at)::timestamptz);

-- name: AdminListOrders :many
SELECT o.id,
       o.order_number,
       o.user_id,
       o.status,
       o.currency,
       o.pricing_total,
       o.pricing_subtotal,
       o.pricing_discount,
       o.pricing_tax,
       o.pricing_shipping,
       o.applied_voucher_code,
       o.created_at,
       o.updated_at,
       u.name  AS customer_name,
       u.email AS customer_email,
       COALESCE((SELECT SUM(qty) FROM order_items WHERE order_id = o.id), 0)::int AS items_count,
       COALESCE((SELECT status::text FROM payments WHERE order_id = o.id AND tenant_id = o.tenant_id ORDER BY created_at DESC LIMIT 1), '')::text AS payment_status,
       (SELECT courier FROM shipments WHERE order_id = o.id AND tenant_id = o.tenant_id LIMIT 1) AS courier,
       (SELECT tracking_number FROM shipments WHERE order_id = o.id AND tenant_id = o.tenant_id LIMIT 1) AS tracking_number
FROM orders o
LEFT JOIN users u ON u.id = o.user_id
WHERE o.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(status)::order_status IS NULL OR o.status = sqlc.arg(status)::order_status)
  AND (sqlc.narg(search)::text IS NULL
       OR o.order_number ILIKE '%' || sqlc.arg(search)::text || '%'
       OR u.email ILIKE '%' || sqlc.arg(search)::text || '%'
       OR u.name ILIKE '%' || sqlc.arg(search)::text || '%')
  AND (sqlc.narg(start_at)::timestamptz IS NULL OR o.created_at >= sqlc.arg(start_at)::timestamptz)
  AND (sqlc.narg(end_at)::timestamptz IS NULL OR o.created_at < sqlc.arg(end_at)::timestamptz)
ORDER BY o.created_at DESC, o.id
LIMIT sqlc.arg(limit_value) OFFSET sqlc.arg(offset_value);

-- name: AdminGetOrder :one
SELECT o.id,
       o.order_number,
       o.user_id,
       o.status,
       o.currency,
       o.pricing_total,
       o.pricing_subtotal,
       o.pricing_discount,
       o.pricing_tax,
       o.pricing_shipping,
       o.applied_voucher_code,
       o.shipping_address,
       o.shipping_option,
       o.notes,
       o.created_at,
       o.updated_at,
       u.name  AS customer_name,
       u.email AS customer_email,
       COALESCE((SELECT SUM(qty) FROM order_items WHERE order_id = o.id), 0)::int AS items_count,
       COALESCE((SELECT status::text FROM payments WHERE order_id = o.id AND tenant_id = o.tenant_id ORDER BY created_at DESC LIMIT 1), '')::text AS payment_status,
       (SELECT courier FROM shipments WHERE order_id = o.id AND tenant_id = o.tenant_id LIMIT 1) AS courier,
       (SELECT tracking_number FROM shipments WHERE order_id = o.id AND tenant_id = o.tenant_id LIMIT 1) AS tracking_number
FROM orders o
LEFT JOIN users u ON u.id = o.user_id
WHERE o.id = sqlc.arg(id)
  AND o.tenant_id = sqlc.arg(tenant_id)
LIMIT 1;

-- name: AdminOrderStats :one
-- Revenue rule (docs/contracts/analytics.md): total_revenue is net of
-- non-FAILED refunds over revenue orders; average_order_value =
-- total_revenue / revenue_orders. Status counters count every order.
WITH refunded AS (
    SELECT rf.order_id, SUM(rf.amount)::bigint AS amount
    FROM refunds rf
    WHERE rf.tenant_id = sqlc.arg(tenant_id) AND rf.status <> 'FAILED'
    GROUP BY rf.order_id
)
SELECT COUNT(*)::bigint                                                                    AS total_orders,
       COALESCE(SUM(o.pricing_total - COALESCE(r.amount, 0)) FILTER (WHERE o.status IN ('PAID','PACKED','SHIPPED','OUT_FOR_DELIVERY','DELIVERED') AND (r.order_id IS NULL OR r.amount < o.pricing_total)), 0)::bigint AS total_revenue,
       COUNT(*) FILTER (WHERE o.status IN ('PAID','PACKED','SHIPPED','OUT_FOR_DELIVERY','DELIVERED') AND (r.order_id IS NULL OR r.amount < o.pricing_total))::bigint AS revenue_orders,
       COUNT(*) FILTER (WHERE o.status = 'PENDING_PAYMENT')::bigint                        AS pending_orders,
       COUNT(*) FILTER (WHERE o.status = 'PAID')::bigint                                   AS paid_orders,
       COUNT(*) FILTER (WHERE o.status IN ('SHIPPED', 'OUT_FOR_DELIVERY'))::bigint         AS shipped_orders,
       COUNT(*) FILTER (WHERE o.status = 'DELIVERED')::bigint                              AS delivered_orders,
       COUNT(*) FILTER (WHERE o.status = 'CANCELLED')::bigint                              AS cancelled_orders,
       COUNT(*) FILTER (WHERE o.status = 'EXPIRED')::bigint                                AS expired_orders,
       COALESCE(SUM(o.pricing_total - COALESCE(r.amount, 0)) FILTER (WHERE o.status IN ('PAID','PACKED','SHIPPED','OUT_FOR_DELIVERY','DELIVERED') AND (r.order_id IS NULL OR r.amount < o.pricing_total))
                / NULLIF(COUNT(*) FILTER (WHERE o.status IN ('PAID','PACKED','SHIPPED','OUT_FOR_DELIVERY','DELIVERED') AND (r.order_id IS NULL OR r.amount < o.pricing_total)), 0), 0)::bigint AS average_order_value
FROM orders o
LEFT JOIN refunded r ON r.order_id = o.id
WHERE o.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(start_at)::timestamptz IS NULL OR o.created_at >= sqlc.arg(start_at)::timestamptz)
  AND (sqlc.narg(end_at)::timestamptz IS NULL OR o.created_at < sqlc.arg(end_at)::timestamptz);

-- name: AdminCountCustomers :one
SELECT COUNT(DISTINCT u.id)::bigint
FROM users u
JOIN tenant_memberships tm ON tm.user_id = u.id
WHERE tm.tenant_id = sqlc.arg(tenant_id)
  AND NOT ('admin' = ANY(u.roles));

-- name: AdminCountProductsTotal :one
SELECT COUNT(*)::bigint
FROM products
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: AdminTopProductsByRevenue :many
-- Item-level gross subtotal of revenue orders (fully refunded orders excluded).
WITH refunded AS (
    SELECT rf.order_id, SUM(rf.amount)::bigint AS amount
    FROM refunds rf
    WHERE rf.tenant_id = sqlc.arg(tenant_id) AND rf.status <> 'FAILED'
    GROUP BY rf.order_id
)
SELECT oi.product_id,
       MIN(oi.title)::text            AS title,
       MIN(oi.slug)::text             AS slug,
       SUM(oi.qty)::bigint            AS units_sold,
       SUM(oi.subtotal)::bigint       AS revenue
FROM order_items oi
JOIN orders o ON o.id = oi.order_id
LEFT JOIN refunded r ON r.order_id = o.id
WHERE o.tenant_id = sqlc.arg(tenant_id)
  AND o.status IN ('PAID','PACKED','SHIPPED','OUT_FOR_DELIVERY','DELIVERED') AND (r.order_id IS NULL OR r.amount < o.pricing_total)
  AND (sqlc.narg(start_at)::timestamptz IS NULL OR o.created_at >= sqlc.arg(start_at)::timestamptz)
  AND (sqlc.narg(end_at)::timestamptz IS NULL OR o.created_at < sqlc.arg(end_at)::timestamptz)
GROUP BY oi.product_id
ORDER BY revenue DESC, oi.product_id
LIMIT sqlc.arg(limit_value);

-- name: AdminListVouchers :many
SELECT v.id,
       v.code,
       v.kind,
       v.value,
       v.percent_bps,
       v.min_spend,
       v.usage_limit,
       v.used_count,
       v.per_user_limit,
       v.valid_from,
       v.valid_to,
       v.combinable,
       v.priority,
       v.product_ids,
       v.category_ids,
       v.brand_ids,
       v.created_at,
       v.updated_at
FROM vouchers v
WHERE v.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(search)::text IS NULL OR v.code ILIKE '%' || sqlc.arg(search)::text || '%')
  AND (sqlc.narg(kind)::discount_kind IS NULL OR v.kind = sqlc.arg(kind)::discount_kind)
ORDER BY v.created_at DESC, v.id
LIMIT sqlc.arg(limit_value) OFFSET sqlc.arg(offset_value);

-- name: AdminCountVouchers :one
SELECT COUNT(*)
FROM vouchers v
WHERE v.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(search)::text IS NULL OR v.code ILIKE '%' || sqlc.arg(search)::text || '%')
  AND (sqlc.narg(kind)::discount_kind IS NULL OR v.kind = sqlc.arg(kind)::discount_kind);

-- name: AdminVoucherStats :one
SELECT COUNT(*)::bigint                                                                     AS total_vouchers,
       COUNT(*) FILTER (
           WHERE (valid_from IS NULL OR valid_from <= now())
             AND (valid_to IS NULL OR valid_to >= now())
             AND (usage_limit IS NULL OR used_count < usage_limit)
       )::bigint                                                                            AS active_vouchers,
       COALESCE(SUM(used_count), 0)::bigint                                                 AS total_usage
FROM vouchers
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: AdminDeleteVoucher :execrows
DELETE FROM vouchers
WHERE code = sqlc.arg(code)
  AND tenant_id = sqlc.arg(tenant_id);

-- Refund-needed payments: the latest payment per order (same "latest" rule as
-- GetLatestPaymentByOrder, plus id as a deterministic tie-break) is PAID while
-- the order is outside the paid lineage. Predicate identical to the
-- REFUND_PENDING derivation in payment.ConsolidatedStatus.
-- name: AdminCountRefundNeededPayments :one
WITH latest AS (
    SELECT DISTINCT ON (order_id) *
    FROM payments
    WHERE tenant_id = sqlc.arg(tenant_id)
    ORDER BY order_id, created_at DESC, id DESC
)
SELECT COUNT(*)
FROM latest p
JOIN orders o ON o.id = p.order_id AND o.tenant_id = sqlc.arg(tenant_id)
WHERE p.status = 'PAID'
  AND o.status NOT IN ('PAID', 'PACKED', 'SHIPPED', 'OUT_FOR_DELIVERY', 'DELIVERED');

-- name: AdminListRefundNeededPayments :many
WITH latest AS (
    SELECT DISTINCT ON (order_id) *
    FROM payments
    WHERE tenant_id = sqlc.arg(tenant_id)
    ORDER BY order_id, created_at DESC, id DESC
)
SELECT p.id,
       p.order_id,
       o.order_number,
       p.provider,
       p.amount,
       o.status AS order_status,
       p.updated_at AS paid_at,
       u.email
FROM latest p
JOIN orders o ON o.id = p.order_id AND o.tenant_id = sqlc.arg(tenant_id)
LEFT JOIN users u ON u.id = o.user_id
WHERE p.status = 'PAID'
  AND o.status NOT IN ('PAID', 'PACKED', 'SHIPPED', 'OUT_FOR_DELIVERY', 'DELIVERED')
ORDER BY p.updated_at DESC, p.id
LIMIT sqlc.arg(limit_value) OFFSET sqlc.arg(offset_value);

-- Drains one refund-needed payment (manual ops: no provider refund is called).
-- Only the latest payment of a non-paid-lineage order that is still PAID
-- qualifies; anything else matches no row (ErrNoRows -> 409 NOT_REFUNDABLE).
-- refunded_amount is set to the paid amount, keeping the refund lifecycle rule
-- (REFUNDED <=> refunded_amount equals the paid amount, migration 000044).
-- name: AdminMarkPaymentRefunded :one
UPDATE payments p
SET status = 'REFUNDED',
    refunded_amount = COALESCE(p.amount, o.pricing_total),
    updated_at = now()
FROM orders o
WHERE p.id = sqlc.arg(id)
  AND p.tenant_id = sqlc.arg(tenant_id)
  AND o.id = p.order_id
  AND o.tenant_id = sqlc.arg(tenant_id)
  AND p.status = 'PAID'
  AND o.status NOT IN ('PAID', 'PACKED', 'SHIPPED', 'OUT_FOR_DELIVERY', 'DELIVERED')
  AND p.id = (
      SELECT id FROM payments
      WHERE order_id = p.order_id AND tenant_id = sqlc.arg(tenant_id)
      ORDER BY created_at DESC, id DESC
      LIMIT 1
  )
RETURNING p.id, p.order_id, p.status, p.amount;
