# Repair: orders stuck in PAID with a shipment

## Background

Until the `fix(order)` change that cast the status parameter of `UpdateOrderStatusIfAllowed` to `order_status`, every call of that query failed with SQLSTATE 42804. Shipment creation (`POST /api/v1/admin/orders/{id}/shipment`) is supposed to move the order to `PACKED`, and courier tracking updates move it on to `SHIPPED`, `OUT_FOR_DELIVERY` and `DELIVERED`. In practice shipment creation failed even earlier (the `shipments` insert lacked the NOT NULL `tenant_id`), so the app is not expected to have created any shipment rows and this repair will most likely match zero rows. It is kept as a safeguard for shipments inserted by other means (manual SQL, imports).

This is a one-off, by-hand procedure. It is **not** a migration: run it per tenant, only after reviewing the diagnostic output.

## 1. Diagnose (per tenant)

Replace `$1` with the tenant id (or run it as a prepared statement).

```sql
SELECT o.id, o.order_number, s.id AS shipment_id, COALESCE(s.last_status, s.status) AS shipment_status, s.last_event_at FROM orders o JOIN shipments s ON s.order_id = o.id AND s.tenant_id = o.tenant_id WHERE o.tenant_id = $1 AND o.status = 'PAID';
```

Review every row: the order is `PAID` although a shipment exists.

## 2. Repair (per tenant, after review)

The `CASE` mirrors `shipmentToOrderStatus` (`internal/shipping/service.go`): `SHIPPED`, `OUT_FOR_DELIVERY` and `DELIVERED` map to the same order status; every other shipment status (`PENDING`, `PICKED`, `IN_TRANSIT`, `RETURNED`) maps to `PACKED`, the status shipment creation sets.

```sql
UPDATE orders o SET status = (CASE COALESCE(s.last_status, s.status) WHEN 'SHIPPED' THEN 'SHIPPED'::order_status WHEN 'OUT_FOR_DELIVERY' THEN 'OUT_FOR_DELIVERY'::order_status WHEN 'DELIVERED' THEN 'DELIVERED'::order_status ELSE 'PACKED'::order_status END), updated_at = now() FROM shipments s WHERE s.order_id = o.id AND s.tenant_id = o.tenant_id AND o.tenant_id = $1 AND o.status = 'PAID' RETURNING o.id, o.status;
```

Run it inside a transaction (`BEGIN; ... ; COMMIT;`) and compare the returned rows with the diagnostic before committing. The `o.status = 'PAID'` predicate makes a second run a no-op.

## Notes

- Both statements are tenant-scoped (`o.tenant_id = $1`, and the shipment must belong to the same tenant).
- No domain events or customer notifications are emitted by this repair; announce manually if needed.
