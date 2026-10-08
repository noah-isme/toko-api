# Expired-reservation sweep (worker)

Checkout reserves stock for `PAYMENT_INTENT_EXPIRES_MIN` (default 15 minutes). When a reservation lapses unpaid, its stock must come back and the unpaid order must be cancelled. Two paths do this:

1. **In checkout**: every `POST /api/v1/checkout` first sweeps its own tenant's expired reservations inside the customer's transaction (unbounded listing).
2. **In the worker** (`/app/worker`, `checkout.Sweeper`): a periodic sweep of every **active** tenant, so stock returns even when the tenant gets no further checkout traffic.

Both cancel only orders that are still `PENDING_PAYMENT` and have no `PAID` payment, expire their `PENDING` payments, return variant stock and flash-sale quota, and emit `order.canceled` (`reason: "reservation_expired"`, `source: "reservation_sweep"`) after their transaction commits. The worker's event bus has the same notifiers as the API (webhook delivery, email via the shared SMTP settings, in-app notification), so a swept cancellation notifies the customer exactly like one from the payment webhook.

## Configuration (worker)

| Variable | Default | Meaning |
|----------|---------|---------|
| `RESERVATION_SWEEP_INTERVAL_SEC` | `60` | Seconds between sweeps. `0` disables the worker sweep (checkout still sweeps its own tenant). |
| `RESERVATION_SWEEP_BATCH` | `200` | Reservations handled per sweep transaction; the sweep pages through a tenant by reservation id (`id > last`) until a batch comes back short or makes no progress. |
| `LOCK_TTL_SEC` | `45` | Expiry of the per-tenant sweep lock (shared with the other worker locks). |

`deploy/k8s/worker.yaml` sets the first two explicitly. The worker logs `reservation sweeper started interval=… batch=…` or `reservation sweeper disabled` at startup.

## Behaviour notes

- **Only `active` tenants are swept** (`tenants.status = 'active'`). Reservations of `inactive`/`suspended` tenants are released only by that tenant's own checkouts or `POST /payments/intent`.
- **Replicas**: the worker runs with `replicas: 2`. Each tenant is guarded by a Redis try-lock `lock:reservation-sweep:<tenantId>` (single `SET NX`, no waiting). Two replicas race on it and the loser skips that tenant for that tick. A Redis error also skips the tick (logged at warn); the next tick retries. The first tick is delayed by a random jitter of up to half the interval so replicas do not start in lockstep.
- **Deadline**: one sweep of all tenants is bounded by the interval; when it runs out, the current batch finishes (or rolls back) and the remaining tenants wait for the next tick. Events for committed batches are emitted on a fresh 10 s context, never on the expired sweep deadline.
- **Contention**: the worker sweep shares the database with the in-checkout sweep. Both lock only expired `RESERVED` rows (`FOR UPDATE`, ordered by id), then payment and order rows, and update `product_variants` in `variant_id` order, the same order checkout reserves in, so they contend only on expired rows. Remaining deadlocks (`40P01`) are detected by Postgres; the sweep logs the failed batch and retries on the next tick.
- **Shutdown**: on SIGTERM the worker cancels the sweeper, waits for the in-flight batch to finish, then closes Redis and the database pool.

## Checking it

```sql
-- expired reservations still waiting for a sweep (should stay near zero)
SELECT tenant_id, count(*) FROM inventory_reservations
WHERE status = 'RESERVED' AND expires_at <= now() - interval '2 minutes'
GROUP BY tenant_id;

-- recent swept cancellations
SELECT aggregate_id, occurred_at, payload FROM domain_events
WHERE topic = 'order.canceled' AND payload->>'source' = 'reservation_sweep'
ORDER BY occurred_at DESC LIMIT 20;
```
