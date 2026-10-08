# Payment Endpoints

> **Last Updated:** 2026-08-07

## 6.1 Create or Reuse Payment Intent

```http
POST /api/v1/payments/intent
Content-Type: application/json
Authorization: Bearer <token>
```

**Request:**

```json
{
  "orderId": "order-uuid",
  "channel": "snap"
}
```

- `orderId` is required and must be a valid order belonging to the authenticated user.
- `channel` is optional and is passed to the configured payment provider.
- `Idempotency-Key` (header) is optional. Recommended value: `payment-intent:<orderId>:<uuid>`, stable while one attempt is in flight and regenerated for the next attempt.
- Same key while the first request is still in flight, or after it succeeded (status < 400): `409 IDEMPOTENT_REPLAY` (`{"error":{"code":"IDEMPOTENT_REPLAY","message":"duplicate request"}}`); the handler does not run again. The key is kept for `IDEMPOTENCY_TTL_SEC` (default 600 s).
- A non-2xx response (or a server panic) releases the key, so a retry with the same key reaches the handler again.
- If the idempotency store (Redis) is unavailable the request is served **without** idempotency rather than failing (fail open; logged and counted in `toko_idempotency_fail_open_total`).
- The server key is the hash of the header value only (not scoped to user, tenant or path), so clients must make keys unique, e.g. `<purpose>:<resourceId>:<uuid>`.

**Response:** `200 OK`

```json
{
  "data": {
    "provider": "midtrans",
    "token": "snap-token-123",
    "redirectUrl": "https://payment.example.com/pay/xxx",
    "expiresAt": "2025-12-08T10:00:00Z"
  }
}
```

- `provider` is always present (e.g. `midtrans`, `xendit`, or `unknown`).
- `token`, `redirectUrl`, and `expiresAt` are provider-dependent and may be omitted when not available.

**Error Response:**

```json
{
  "error": {
    "code": "INTENT_FAILED",
    "message": "..."
  }
}
```

Common error codes: `UNAUTHORIZED`, `BAD_REQUEST`, `NOT_FOUND`, `INTENT_FAILED`, `RESERVATION_EXPIRED`, `ORDER_NOT_PAYABLE`, `INTENT_IN_PROGRESS`, `IDEMPOTENT_REPLAY`.

Before creating or reusing an intent the backend checks that the order can still take a payment. These conflicts are returned as `409 Conflict` (same `error` envelope):

| HTTP | Code | Meaning |
|------|------|---------|
| 409 | `RESERVATION_EXPIRED` | The order's stock reservation has expired. The stock is released, pending payments are marked `EXPIRED` and the order is cancelled; the customer must order again. |
| 409 | `ORDER_NOT_PAYABLE` | The order is not `pending_payment` (for example already paid or cancelled), or all its reservations are already committed. No changes are made. |
| 409 | `IDEMPOTENT_REPLAY` | A request with the same `Idempotency-Key` is still in flight or already succeeded. The handler did not run; an intent created by the first request is still valid. |
| 409 | `INTENT_IN_PROGRESS` | Another request is creating the intent for this order and did not finish within the lock wait (about 20 s). No changes are made; retry after a few seconds (the retry reuses that request's intent). |

**Concurrency.** Everything from the order reload to the payment insert runs under a per-order Redis lock (`lock:payment-intent:<tenant>:<orderId>`, TTL `LOCK_TTL_SEC`, default 45 s; wait up to 20 s = provider timeout 15 s + 5 s). Two concurrent calls for the same order therefore produce one `PENDING` payment: the second waits and reuses it. If Redis itself fails, the call proceeds **without** the lock (fail open: the behaviour before the lock existed, so a Redis outage never blocks checkout); the API logs a warning and increments `toko_lock_fail_open_total{scope="payment_intent"}`.

The provider intent's expiry is capped at the remaining life of the order's live stock reservation (minimum 1 minute), so a customer cannot pay after the stock has been released. For Midtrans the cap is sent to Snap as an `expiry` object (`unit: minute`).

---

## 6.2 Get Consolidated Payment Status

```http
GET /api/v1/payments/{orderId}/status
Authorization: Bearer <token>
```

**Response:** `200 OK`

```json
{
  "data": {
    "status": "PAID"
  }
}
```

**Status values:**

- `PENDING` — no successful payment yet
- `PAID` — payment settled and the order is `paid` (or later in fulfilment)
- `REFUND_PENDING` — the provider reported the payment as paid, but the order could not be settled (for example it was already cancelled, or its stock reservation was gone). The money was received and must be refunded manually; see `payment.refund_needed` in [webhooks](webhooks.md). Admins list these payments with `GET /api/v1/admin/payments/refund-needed` ([admin 6.20](admin.md)); after the refund is made at the provider, `POST /api/v1/admin/payments/{id}/mark-refunded` ([admin 6.21](admin.md)) records it and the consolidated status becomes `REFUNDED`
- `FAILED` — payment failed or order was cancelled
- `EXPIRED` — payment intent expired
- `REFUNDED` — payment refunded

**Error Response:**

```json
{
  "error": {
    "code": "STATUS_ERROR",
    "message": "..."
  }
}
```

Common error codes: `UNAUTHORIZED`, `BAD_REQUEST`, `NOT_FOUND`, `STATUS_ERROR`.

## 6.3 Payment instructions and proof

- `GET /api/v1/payments/{orderId}/instructions` returns the configured method-specific steps, bank details, and QR URL.
- `POST /api/v1/payments/{orderId}/proof` accepts a multipart `proof` file up to 5 MB and stores it privately against the order.
