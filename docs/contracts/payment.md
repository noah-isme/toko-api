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

Common error codes: `UNAUTHORIZED`, `BAD_REQUEST`, `NOT_FOUND`, `INTENT_FAILED`, `RESERVATION_EXPIRED`, `ORDER_NOT_PAYABLE`.

Before creating or reusing an intent the backend checks that the order can still take a payment. Two conflicts are returned as `409 Conflict` (same `error` envelope):

| HTTP | Code | Meaning |
|------|------|---------|
| 409 | `RESERVATION_EXPIRED` | The order's stock reservation has expired. The stock is released, pending payments are marked `EXPIRED` and the order is cancelled; the customer must order again. |
| 409 | `ORDER_NOT_PAYABLE` | The order is not `pending_payment` (for example already paid or cancelled), or all its reservations are already committed. No changes are made. |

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
- `REFUND_PENDING` — the provider reported the payment as paid, but the order could not be settled (for example it was already cancelled, or its stock reservation was gone). The money was received and must be refunded manually; see `payment.refund_needed` in [webhooks](webhooks.md)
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
