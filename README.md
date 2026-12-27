# Backend Toko API

Backend service powering catalogue, checkout, and webhook flows for Toko.

## 📚 Documentation

- **[API Contract](docs/API_CONTRACT.md)** - Complete API documentation for frontend integration
- **[Quick Start for Frontend](docs/QUICK_START_FRONTEND.md)** - Quick guide for frontend developers (Bahasa Indonesia)
- **[TypeScript Types](docs/types.ts)** - TypeScript type definitions for API contracts
- **[Operations SLO](docs/ops/SLO.md)** - Service Level Objectives and performance targets
- **[Runbook](docs/ops/RUNBOOK.md)** - Operations and incident response guide

## Observability & Performance
- **SLO**: public HTTP endpoints p95 < 250 ms and error rate < 0.01; webhook dispatch p99 < 1500 ms. See [`docs/ops/SLO.md`](docs/ops/SLO.md).
- **Prometheus alerts**: defined in [`deploy/prometheus/alerts.yml`](deploy/prometheus/alerts.yml) covering latency, error rate, HTTP saturation, Redis errors, and DB pool saturation. Tune thresholds via environment variables or by editing the rule file.
- **Grafana dashboards**: import JSON definitions from [`deploy/grafana/dashboards`](deploy/grafana/dashboards) (`overview`, `api`, `db_redis`, `webhook`). Each uses auto interval and descriptive legends.
- **Load tests**: scenarios under [`perf/k6`](perf/k6) with execution guidance in [`perf/README.md`](perf/README.md). CI smoke runs via the `perf-smoke` workflow and fails if latency or error budgets regress.

## Operability
- Queue & breaker metrics diekspos melalui dashboard [`queue_breaker.json`](deploy/grafana/dashboards/queue_breaker.json) dan alert Prometheus [`alerts_queue_breaker.yml`](deploy/prometheus/alerts_queue_breaker.yml).
- Admin DLQ endpoints tersedia di `/api/v1/admin/queue/*` untuk list, replay, dan stats antrean.

## Operations
- Database tuning indexes shipped in `migrations/000015_perf_indexes.up.sql`.
- Connection pool, statement cache, and concurrency guard configurable via environment variables (`DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME_MIN`, `DB_STATEMENT_CACHE_CAPACITY`, `HTTP_MAX_INFLIGHT`).
- Redis cache prefix & TTLs adjustable (`REDIS_CACHE_PREFIX`, `CATALOG_CACHE_TTL_SEC`, `ANALYTICS_CACHE_TTL_SEC`).

## Scalability & Resilience
- Outbound Payment, Shipping, and Webhook clients run through circuit breakers with jittered retries and request timeouts.
- Background workers run in `cmd/worker` for webhook, email, and analytics tasks; the API only publishes jobs.
- Redis-backed distributed locks guard idempotent delivery and settlement replay flows.
- Graceful shutdown toggles readiness and drains inflight HTTP requests and queue jobs.
- Chaos playbooks live under `perf/chaos` to rehearse provider, Redis, and DB failure scenarios.

## 🛠 Development

### Prerequisites
- Go 1.22+
- Docker & Docker Compose
- [Air](https://github.com/cosmtrek/air) (for live reload)

### Local Development
1. Start infrastructure: `docker-compose up -d`
2. Run with live reload:
   ```bash
   make dev
   ```
   Or run directly with air:
   ```bash
   air
   ```

The example configuration uses deterministic mock shipping rates. In
`development`, the API also falls back to `rajaongkir-mock` when
`SHIPPING_PROVIDER=rajaongkir` has no `RAJAONGKIR_API_KEY`. To run the
storefront's real-API E2E suite without changing `.env` or requiring external
shipping credentials, start the API with:

```bash
make dev-e2e
```

This target overrides `SHIPPING_PROVIDER` for the API process only. Mock
shipping providers are rejected when `APP_ENV=production`.

Shipping is priced on the server. The cart quote endpoint, `POST /checkout/draft`
and `POST /checkout` share one quoter, configured by:

| Variable | Default | Meaning |
|---|---|---|
| `SHIPPING_DEFAULT_WEIGHT_GRAM` | `1000` | Parcel weight of every quote. The client's `weightGram` is ignored. |
| `SHIPPING_COURIERS` | `jne` | Comma-separated courier allow-list. |
| `SHIPPING_QUOTE_CACHE_TTL` | `15m` | How long a quote is cached in Redis (Go duration; `0` disables). |

### Database Migrations
Migrations are embedded into a dedicated binary (`cmd/migrate`, see `embed.go`),
so no external CLI is required and a built image always carries exactly the
schema its code expects.

```bash
export DATABASE_URL=postgres://postgres:postgres@localhost:5432/toko?sslmode=disable
make migrate-up        # apply everything pending
make migrate-version   # show the current version
make migrate-down      # roll back one migration
```

A dirty schema (a previous run that failed partway) exits non-zero rather than
continuing; resolve it manually, then `go run ./cmd/migrate force <version>`.

The current commerce feature migrations are applied in order after the base
schema:

- `000027_inventory_reservations` — inventory reservation support.
- `000028_customer_operations` — returns, refunds, and support tickets.
- `000029_tenant_memberships` — tenant membership and role enforcement.
- `000030_campaigns` — voucher/flash-sale campaign data.
- `000031_privacy_preferences` — persisted account privacy controls.
- `000032_payment_proofs` — private payment-proof storage.
- `000033_flash_sale_cart_items` — campaign-aware cart reservations.
- `000034_flash_sale_order_items` — atomic flash-sale quota reservations tied to orders.
- `000047_outbox_columns` — `domain_events` outbox columns (`dispatched_at`, `dispatch_attempts`, `last_dispatch_error`) and `notifications.event_id`.
- `000048_notifications_event_user_unique` — unique `(event_id, user_id)` index on `notifications`, built `CONCURRENTLY`.

Rollback for 000047/000048: roll the `api`/`worker` binaries back first, then
`migrate down`; the new binaries write the columns these migrations add. Dirty
state recovery is described in `docs/ops/RUNBOOK.md`.

Payment instructions use the merchant values in `.env`/`.env.example`:
`PAYMENT_BANK_NAME`, `PAYMENT_BANK_ACCOUNT_NAME`,
`PAYMENT_BANK_ACCOUNT_NUMBER`, and optional `PAYMENT_QR_URL`.

### Transactional Email
Password reset and email verification links are only delivered when SMTP is
configured. Without `SMTP_HOST` the API still starts, but logs a warning and
drops the messages — the tokens are created and nobody receives them.

```bash
SMTP_HOST=smtp.example.com
SMTP_PORT=587            # 465 with SMTP_IMPLICIT_TLS=true
SMTP_USERNAME=...        # optional, omit for an unauthenticated relay
SMTP_PASSWORD=...
SMTP_FROM=no-reply@toko.example
PUBLIC_BASE_URL=https://toko.example   # storefront origin used to build the links
```

`PUBLIC_BASE_URL` matters: without it the emailed links are relative and no mail
client can follow them.

### Background delivery (worker)
Order, payment and shipment emails and web pushes are not sent by the API. The
API stores each domain event (outbox) and enqueues opaque `email-delivery` /
`push-delivery` tasks; `cmd/worker` renders and sends them, retrying with
backoff (`QUEUE_BACKOFF_*`) and parking a task in the dead-letter queue
(`GET /api/v1/admin/queue/dlq?kind=email-delivery`) after `QUEUE_MAX_ATTEMPTS`.
The worker also runs the outbox relay, which re-dispatches events whose fan-out
failed (`OUTBOX_RELAY_*`). Run the worker with the same `SMTP_*` and
`PUSH_VAPID_*` settings as the API, or these messages are never delivered.
Password reset and verification mails stay synchronous in the API.

### Web Push
Web push uses VAPID. Generate a key pair once per environment:

```bash
make vapid-keys          # prints PUSH_VAPID_PUBLIC_KEY=... and PUSH_VAPID_PRIVATE_KEY=...
```

```bash
PUSH_VAPID_PUBLIC_KEY=...     # served to browsers by GET /api/v1/push/vapid-key
PUSH_VAPID_PRIVATE_KEY=...    # secret
PUSH_VAPID_SUBJECT=mailto:ops@toko.example   # or ops@toko.example, or https://toko.example/contact; default mailto:<NOTIFY_FROM_EMAIL>
PUSH_TTL_SEC=86400            # how long push services keep an undelivered message
PUSH_ENDPOINT_ALLOWED_HOSTS=  # empty = fcm.googleapis.com,.push.services.mozilla.com,.notify.windows.com,web.push.apple.com,.push.apple.com ("." = any subdomain, "*" = any https DNS host)
PUSH_MAX_SUBSCRIPTIONS_PER_USER=10   # least recently (re)subscribed beyond this are evicted
RATE_LIMIT_PUSH_TEST_MAX=5           # POST /push/send-test calls per user per window
RATE_LIMIT_PUSH_TEST_WINDOW_SEC=60
QUEUE_CONCURRENCY_PUSH=4
```

Both keys must be set together; with neither set the API and worker boot with
push disabled (a warning is logged), `GET /push/vapid-key` and
`POST /push/send-test` return `503 PUSH_DISABLED`, and no pushes are queued.
Setting only one key is a startup error, and so is an unusable pair: both keys
must be base64url (URL-safe alphabet, padding optional, no quotes), the private
key must decode to 32 bytes, the public key to a 65-byte uncompressed P-256
point, and the public key must be the one derived from the private key. Keep the
same key pair: rotating it invalidates every stored browser subscription.

When `APP_ENV=production`, startup rejects unsafe or incomplete configuration.
Use a random `JWT_SECRET` of at least 32 bytes, set
`REFRESH_COOKIE_SECURE=true`, provide HTTPS `PUBLIC_BASE_URL` and
`CORS_ALLOWED_ORIGINS`, disable `PAYMENT_SANDBOX`, and configure the selected
payment, shipping, and SMTP providers with real credentials. TLS verification
must remain enabled.

### Deployment
The image builds three entrypoints — `/app/api`, `/app/worker` and
`/app/migrate`, and runs as an unprivileged user. Build and push an immutable
release tag, then replace `RELEASE_TAG` in the three Kubernetes manifests with
that same tag. Run migrations to completion before rolling out:

```bash
kubectl create -f deploy/k8s/migrate-job.yaml
kubectl wait --for=condition=complete --timeout=300s job -l app=backend-toko-migrate
kubectl apply -f deploy/k8s/deployment.yaml -f deploy/k8s/worker.yaml
```

The migration Job is deliberately a Job and not an initContainer: initContainers
run once per pod, so replicas would race concurrent migrations against one
database.
