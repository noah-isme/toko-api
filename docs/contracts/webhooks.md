# Webhook Endpoints

> **Last Updated:** 2026-08-07

Webhooks are public endpoints invoked by external payment gateways and shipping couriers. They do **not** require a `Bearer` token; authentication is provider-specific (signature verification, API keys, etc.).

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

On success the backend updates the payment status and settles the order inside one transaction. Voucher settlement (the `voucher_usages` row and the `used_count` increment) runs inside that same transaction, so a failed or rolled-back settlement leaves no voucher usage behind; a voucher settlement failure answers `500 VOUCHER_SETTLEMENT_FAILED` and the provider retries. Lock order inside the transaction is reservations -> payment -> order -> voucher (the voucher row is locked last; no other voucher writer holds reservation/payment/order locks). The response body is empty. A duplicate delivery of the same body is answered `409 REPLAY` while its replay key is kept (the key is kept after a `204` and released after any error, so a provider retry of a failed delivery is processed).

**Payment received for an order that cannot be settled.** When a `PAID` notification arrives and the order cannot move to `paid` (for example it was cancelled, or none of its stock reservations can be committed), the backend keeps the payment as `PAID` because the money arrived, but leaves the order as it is: no stock or voucher settlement and no `order.paid` event. It logs a warning (`payment received for non-payable order: refund needed`) and emits the `payment.refund_needed` event with payload `orderId`, `paymentId`, `amount`, `orderStatus` and `reason`. The response is still `204 No Content`. `GET /payments/{orderId}/status` then reports `REFUND_PENDING` and operations must refund the payment manually. A duplicate `PAID` delivery settles nothing and emits nothing.

**`REFUNDED` is terminal; provider refund notifications are acknowledged and ignored.** Once a payment is `REFUNDED` (set by `POST /api/v1/admin/payments/{id}/mark-refunded`, see [admin 6.21](admin.md)), any later delivery for it (a re-sent `settlement`, a `pending`, an `expire`) is answered `204 No Content` and writes nothing: no status change, no settlement, no `payment.refund_needed`, no voucher usage. A provider refund notification (Midtrans `refund`, or a `REFUNDED` status) is likewise answered `204` and ignored whatever the payment's state, so the admin action stays the single writer of `REFUNDED` on this path. Every refund-needed payment also increments the Prometheus counter `toko_payment_refund_needed_total{provider,reason}` (alert `PaymentRefundNeeded`).

**`order.canceled` event topics.** Every `order.canceled` domain event carries the same payload keys: `orderId`, `paymentId`, `status`, plus `userId` and `email` when the order has a customer; the expiry and admin paths add `reason` and/or `source`. Events are emitted only after the cancelling transaction commits, and an order is reported only when its `PENDING_PAYMENT -> CANCELLED` transition actually happened.

| Emitter | `status` | `paymentId` | `reason` | `source` |
|---------|----------|-------------|----------|----------|
| Payment webhook (`FAILED` / `EXPIRED` notification cancels a pending order) | payment status (`FAILED` / `EXPIRED`) | the payment | (absent) | (absent) |
| `POST /payments/intent` payable guard (reservation expired, `409 RESERVATION_EXPIRED`) | `EXPIRED` | `""` | `reservation_expired` | `intent_guard` |
| Expired-reservation sweep (inside `POST /checkout`, and the worker's periodic sweep; see [checkout](checkout.md)) | `EXPIRED` | `""` | `reservation_expired` | `reservation_sweep` |
| Admin `PATCH /admin/orders/{id}/status` to `CANCELLED` | `CANCELLED` | `""` | (absent) | `admin` |

**Common Error Response:**

```json
{
  "error": {
    "code": "INVALID_SIGNATURE",
    "message": "signature verification failed"
  }
}
```

Common error codes: `PAYMENT_NOT_CONFIGURED`, `PROVIDER_NOT_SUPPORTED`, `INVALID_BODY`, `WEBHOOK_INVALID`, `INVALID_SIGNATURE`, `REPLAY`, `INVALID_ORDER_ID`, `AMOUNT_MISMATCH`, `PAYMENT_NOT_FOUND`, `PAYMENT_UPDATE_ERROR`, `TX_ERROR`, `TX_COMMIT_ERROR`, `SETTLEMENT_FAILED`, `VOUCHER_SETTLEMENT_FAILED` (plus other settlement errors with a `*_ERROR` / `*_FAILED` code).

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
