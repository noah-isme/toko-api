-- The shipment inherits the order's tenant (shipments.tenant_id is NOT NULL).
-- pgx.ErrNoRows means the order does not exist.
-- name: CreateShipment :one
INSERT INTO shipments (order_id, tenant_id, status, courier, tracking_number, history, last_status, last_event_at)
SELECT o.id, o.tenant_id, 'PENDING', sqlc.narg(courier), sqlc.narg(tracking_number), '[]'::jsonb, 'PENDING', now()
FROM orders o
WHERE o.id = sqlc.arg(order_id)
RETURNING id, order_id, status, courier, tracking_number, history, last_status, last_event_at;

-- name: GetShipmentByOrder :one
SELECT id, order_id, status, courier, tracking_number, history, last_status, last_event_at
FROM shipments
WHERE order_id = $1
LIMIT 1;

-- name: UpdateShipmentStatus :one
UPDATE shipments
SET status = $2,
    last_status = $2,
    last_event_at = now()
WHERE id = $1
RETURNING id;

-- name: InsertShipmentEvent :one
INSERT INTO shipment_events (shipment_id, status, description, location, occurred_at, raw_payload)
VALUES (sqlc.arg(shipment_id), sqlc.arg(status), sqlc.arg(description), sqlc.arg(location), COALESCE(sqlc.arg(occurred_at)::timestamptz, now()), sqlc.arg(raw_payload))
RETURNING id, shipment_id, status, description, location, occurred_at, raw_payload, created_at;

-- name: ListShipmentEvents :many
SELECT id, shipment_id, status, description, location, occurred_at, raw_payload, created_at
FROM shipment_events
WHERE shipment_id = $1
ORDER BY occurred_at ASC, created_at ASC;
