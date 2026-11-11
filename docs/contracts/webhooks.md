# Webhook Endpoints

> **Last Updated:** 2026-10-25

Webhooks are public endpoints invoked by external payment gateways and shipping couriers. They do **not** require a `Bearer` token; authentication is provider-specific (signature verification, API keys, etc.).

> Outbound webhook endpoints (`/api/v1/admin/webhooks`) never receive the product alert topics `alert.back_in_stock` and `alert.price_drop`. Those events carry customer data and are only delivered as in-app notifications and email (see [Product Alerts](alerts.md)).

---

## Payment Notification Webhook

```http
POST /api/v1/webhooks/payment/{provider}
Content-Type: application/json
```

The `{provider}` path parameter is the payment provider key (`midtrans`, `xendit`, or `stub`). The request body and authentication are provider-specific. The route is exempt from bearer auth and CSRF.

**Midtrans** does not send a signature header; the signature is the `signature_key` field of the body. The required body fields are `order_id`, `status_code`, `gross_amount`, `signature_key` and `transaction_status`:

```json
{
  "transaction_id": "xxx",
  "order_id": "order-uuid",
  "payment_type": "bank_transfer",
  "transaction_status": "settlement",
  "status_code": "200",
  "gross_amount": "21135000.00",
  "signature_key": "<128 lowercase hex chars>"
}
```

`signature_key = SHA512(order_id + status_code + gross_amount + ServerKey)`, a plain SHA-512 digest (not an HMAC) over the concatenated strings exactly as they appear in the body, encoded as lowercase hex. A mismatch returns `401 INVALID_SIGNATURE`.

**Xendit** authenticates with the `x-callback-token` header (compared with `XENDIT_CALLBACK_TOKEN`, falling back to `XENDIT_SECRET_KEY`).

**Response:** `204 No Content`

Processing rules:

- The settlement transaction locks the order row first, so it serialises with the checkout-expiry
  job, customer cancel, admin payment confirmation and intent creation.
- Payment rows and `payment_events` change only on a real state transition: `PAID` is applied
  unless the payment is already `PAID`/`REFUNDED`; `FAILED`/`EXPIRED` only replace `PENDING`;
  `PENDING`/`REFUNDED` callbacks never overwrite anything. A callback that changes nothing returns
  `204` and emits nothing, so retries and duplicate callbacks (Midtrans `capture` + `settlement`)
  are idempotent.
- `PAID` for a `PENDING_PAYMENT` order: order `PAID` through the status guard, reservations and
  flash-sale quota committed, voucher settled, `order.paid` emitted once. Voucher settlement (the
  `voucher_usages` row and the `used_count` increment) runs inside the same transaction (vouchers
  are last in the lock order), so a failed or rolled-back settlement leaves no voucher usage
  behind; a voucher failure answers `500 SETTLEMENT_ERROR` and the provider retries.
- `PAID` for an order that is no longer `PENDING_PAYMENT` (`EXPIRED`, `CANCELLED`, or a second
  payment for a `PAID` order): late-payment path (payment.md 6.5). The payment is stored as `PAID`
  because the money arrived, the order is left as it is (no stock or voucher settlement, no
  `order.paid`), the ops-only `payment.late` event is emitted (no email in its payload) and the
  response is still `204`. `GET /payments/{orderId}/status` then reports `REFUND_PENDING`; admins
  list these payments with `GET /api/v1/admin/payments/refund-needed` ([admin 6.35](admin.md)) and,
  after refunding at the provider, record it with `POST /api/v1/admin/payments/{id}/mark-refunded`
  ([admin 6.36](admin.md)). Each late payment increments
  `toko_payment_refund_needed_total{provider,reason="order_not_payable"}` (alert
  `PaymentRefundNeeded`) and `toko_payment_late_total{provider}`.
- Refund notifications (`REFUNDED`, `PARTIALLY_REFUNDED`), and any notification for a payment that
  is already (partially) refunded, are recorded as `payment_events` only: the payment, order and
  voucher are not touched and nothing is emitted. `REFUNDED` is therefore terminal; it is written
  only by the admin refund flows (including mark-refunded).
- `EXPIRED` for a pending order: order `EXPIRED`, stock released, `payment.expired` +
  `order.canceled`. `FAILED`: order `CANCELLED`, stock released, `payment.failed` + `order.canceled`.
  Stock is released only when this callback terminated the order.

**`order.canceled` emitters.** Payloads carry `orderId`, `tenantId`, `status`, plus `userId` and
`email` when the order has a customer. Events are emitted only after the change commits.

| Emitter | `status` | Extra keys |
|---------|----------|------------|
| Payment webhook (`FAILED` / `EXPIRED` notification for a pending order) | payment status (`FAILED` / `EXPIRED`) | `paymentId` |
| Checkout-expiry job (payment deadline + grace passed; see [checkout](checkout.md)) | `EXPIRED` | `paymentId?`, `orderNumber?`, `reason: "payment_deadline"`, `source: "worker"` |
| Admin `PATCH /admin/orders/{id}/status` to `CANCELLED` | `CANCELLED` | `source: "admin"` |
- Replay protection: the key `wh:<provider>:sha256(body)` is kept only when the request succeeded
  (2xx). After a failed request (4xx/5xx other than `409 REPLAY`) the provider's retry with the same
  body is processed again.

**Common Error Response:**

```json
{
  "error": {
    "code": "INVALID_SIGNATURE",
    "message": "signature verification failed"
  }
}
```

Common error codes: `PAYMENT_NOT_CONFIGURED`, `PROVIDER_NOT_SUPPORTED`, `INVALID_BODY`, `WEBHOOK_INVALID`, `INVALID_SIGNATURE`, `REPLAY`, `REPLAY_STORE_ERROR`, `INVALID_ORDER_ID`, `ORDER_NOT_FOUND`, `PAYMENT_NOT_FOUND`, `AMOUNT_MISMATCH`, `SETTLEMENT_ERROR`.

### Outbound webhooks (domain events)

Domain events are delivered only to the active webhook endpoints of the **event's tenant** (the
order's tenant). Endpoints belong to the tenant they were created in (`POST /api/v1/admin/webhooks`
stores the request's tenant), and the admin API only lists, updates or deletes the request tenant's
endpoints. Events emitted without a tenant are not delivered (logged as a warning). Topics:
`order.created`, `order.paid`, `order.canceled`, `payment.failed`, `payment.expired`,
`payment.late` (ops only, see payment.md 6.5), `payment.proof_unreviewed` (ops only, see
payment.md 6.4), `shipment.shipped`, `shipment.out_for_delivery`,
`shipment.delivered`. Events are emitted only on real state changes.

---

## Shipping Courier Webhook

```http
POST /api/v1/webhooks/shipping/{courier}
Content-Type: application/json
X-Webhook-Secret: <SHIPPING_WEBHOOK_SECRET>
```

The `{courier}` path parameter identifies the shipping provider (e.g. `jne`, `sicepat`). The payload can be sent as JSON or as query parameters; the handler accepts both and merges them.

**Authentication:** the courier must send the shared secret configured in `SHIPPING_WEBHOOK_SECRET` in the `X-Webhook-Secret` header (compared in constant time). The check runs before replay protection and before any database work.

- Secret configured, header missing or different: `401 UNAUTHORIZED`.
- Secret not configured: the request is accepted only when `APP_ENV=development` (the API logs a warning for every such request); in every other environment it is rejected with `401 UNAUTHORIZED` (fail closed). The API also logs a startup warning whenever the secret is unset, because `APP_ENV` defaults to `development`.

**Request body (JSON):**

```json
{
  "orderId": "order-uuid",
  "trackingNumber": "JP1234567890",
  "externalStatus": "in_transit",
  "description": "Paket telah tiba di transit hub Jakarta",
  "location": "Jakarta",
  "occurredAt": "2025-12-07T10:00:00Z"
}
```

**Query parameter alternative:**

```http
POST /api/v1/webhooks/shipping/jne?orderId=order-uuid&tracking=JP1234567890&status=in_transit&description=Paket%20telah%20tiba&location=Jakarta&occurredAt=2025-12-07T10:00:00Z
```

**Fields:**

- `orderId` — required, order UUID or order number resolved by the service
- `trackingNumber` — optional, courier tracking number
- `externalStatus` / `status` — required, external courier status label
- `description` — optional, human-readable event description
- `location` — optional, event location
- `occurredAt` — optional, RFC3339 timestamp

**Recognised external status labels** (case-insensitive):

- `picked`, `pickup` → `PICKED`
- `shipped`, `in_transit`, `in-transit` → `SHIPPED`
- `out_for_delivery`, `out-for-delivery` → `OUT_FOR_DELIVERY`
- `delivered` → `DELIVERED`

Unknown statuses are rejected with `400 Bad Request`.

**Response:** `204 No Content`

On success the backend appends a shipment event and updates the shipment status. The response body is empty.

**Common Error Response:**

```json
{
  "error": {
    "code": "INVALID_STATE",
    "message": "shipment transition not allowed"
  }
}
```

Common error codes: `UNAUTHORIZED` (401, missing or wrong `X-Webhook-Secret`), `BAD_REQUEST`, `REPLAY`, `NOT_FOUND`, `INVALID_STATE`, `INTERNAL`.

---

## Shipment tracking poller (worker)

Besides courier webhooks, the worker's `shipment_tracking` job polls the carrier (RajaOngkir
waybill) for shipments in `SHIPPED` / `OUT_FOR_DELIVERY`. It applies only forward changes
(`SHIPPED` → `OUT_FOR_DELIVERY` → `DELIVERED`) through the same service path as this webhook, so
shipment events, order status, customer email and `shipment.*` events behave identically. Polled
events have `occurredAt` = carrier time (WIB converted to UTC), `description`/`location` from the
carrier and `rawPayload` `{source: "tracking_poll", status, description, location, occurredAt}`.
`DELIVERED` is taken only from the carrier's delivered flag / delivery status, never from manifest
text. Events older than `SHIPMENT_TRACK_SILENT_AFTER_HOURS` (default 48 h) are recorded without
customer notifications or domain events.

