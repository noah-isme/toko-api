# Checkout Endpoints

> **Last Updated:** 2026-11-13

## 4.1 Create Order (Checkout)

```http
POST /api/v1/checkout
Content-Type: application/json
Authorization: Bearer <token>
```

**Request:**
```json
{
  "cartId": "cart-uuid",
  "shippingAddressId": "address-uuid",
  "shippingService": "jne-reg",
  "shippingCost": 15000,
  "paymentMethod": "bank_transfer",
  "notes": "Please call before delivery"
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `cartId` | string (uuid) | Yes | ID of the cart to check out |
| `shippingAddressId` | string (uuid) | Yes | ID of the user's saved shipping address. Must belong to the authenticated user. |
| `shippingService` | string | Yes | Shipping service id `<courier>-<service>` (e.g. `jne-reg`), built from the shipping quote (`courier` + `service`). The server prices it; an id without a courier prefix or with an unknown courier or service is `400 SHIPPING_SERVICE_INVALID`. |
| `shippingCost` | integer | No | The cost in IDR the shopper was shown (the *expected* cost). It is never charged: the server quotes the rate again from the address city and `shippingService` and charges that. If sent and different, the request fails with `409 SHIPPING_COST_CHANGED`. Omit it to accept the server rate. |
| `paymentMethod` | string (enum) | Yes | One of the payment methods listed below. |
| `notes` | string | No | Optional order notes (max 500 chars). |

**Shipping pricing.** The destination is the stored address row's `city` (an empty city is `400 BAD_REQUEST`), the package weight is a server setting, and rates come from the same quoter (15-minute cache) as `POST /carts/{id}/quote/shipping`, so a rate the shopper was quoted is the rate checkout charges. The order's `shipping_option` JSON is stored as `{courier, service, etd, cost}`, where `service` is the provider's value (e.g. `REG`, not `jne-reg`) and `cost` is the quoted price. A provider failure is `502 SHIPPING_UNAVAILABLE`; there is no fallback to the client's value. If no shipping provider is configured the API answers `503 UNAVAILABLE`.

**Response:** `201 Created`
```json
{
  "data": {
    "orderId": "order-uuid",
    "orderNumber": "ORD-20251207-001",
    "status": "pending_payment",
    "total": 21135000,
    "currency": "IDR",
    "paymentMethod": "bank_transfer",
    "paymentUrl": "https://payment.gateway.com/pay/xxx",
    "paymentExpiry": "2025-12-08T10:00:00Z",
    "createdAt": "2025-12-07T10:00:00Z"
  }
}
```

| Field | Type | Description |
|-------|------|-------------|
| `orderId` | string (uuid) | Internal order ID |
| `orderNumber` | string | Human-readable order number, format `ORD-YYYYMMDD-NNN` (see below) |
| `status` | string | Order status (lowercase, see status flow) |
| `total` | integer | Total amount in IDR (subtotal - discount + tax + shipping) |
| `currency` | string | Currency code, always `IDR` |
| `paymentMethod` | string | Echo of the request `paymentMethod` |
| `paymentUrl` | string | Payment gateway redirect URL. May be empty string if the payment provider is not configured. |
| `paymentExpiry` | string (date-time) \| null | When the payment intent expires (typically 15 min). `null` if no intent was created. |
| `createdAt` | string (date-time) | Order creation timestamp |

### Order Number Format

`orderNumber` follows the pattern `ORD-YYYYMMDD-NNN`:
- `YYYYMMDD` — the UTC date of order creation
- `NNN` — a zero-padded sequence number starting at `001`, incremented per order within the same UTC day

Example: the first order on 2025-12-07 is `ORD-20251207-001`, the second is `ORD-20251207-002`.

### Payment Methods

- `bank_transfer` - Bank Transfer
- `virtual_account` - Virtual Account
- `credit_card` - Credit Card
- `ewallet_gopay` - GoPay
- `ewallet_ovo` - OVO
- `ewallet_dana` - DANA

Requests with a `paymentMethod` not in this list are rejected with `400 BAD_REQUEST`.

### Payment Provider Behavior

On successful checkout, the backend automatically creates a payment intent via the configured provider (Midtrans or Xendit):
- `paymentUrl` — the provider's redirect URL for the customer to complete payment
- `paymentExpiry` — when the intent expires (default 15 minutes; for Midtrans this is also the provider-side deadline for every method, including VA and bank transfer)

If no payment provider is configured or intent creation fails, the order is still created with status `pending_payment`. In this case `paymentUrl` is an empty string and `paymentExpiry` is `null`. The provider error is logged server-side (`checkout: payment intent not created`) and the response is still `201 Created`; the stock reservation is kept (released by the checkout-expiry job if the order is never paid). The customer can retry payment via `POST /api/v1/payments/intent` while the reservation is live. Once the reservation has expired (default 15 minutes, `PAYMENT_INTENT_EXPIRES_MIN`), that call returns `409 RESERVATION_EXPIRED`, releases the stock and cancels the order, so the customer must order again.

### Expired orders and `order.canceled`

Checkout does not sweep other orders' reservations. An unpaid order keeps its stock reserved until its payment deadline (the latest payment's `expiresAt`, or `createdAt` + `PAYMENT_INTENT_EXPIRES_MIN` when it has no payment) plus a grace period has passed; the worker's checkout-expiry job then moves it to `expired`, expires its pending payments, returns its stock and flash-sale quota, and emits `payment.expired` and `order.canceled` (`reason: "payment_deadline"`, `source: "worker"`; see [webhooks](webhooks.md)). The job runs only when `WORKER_JOBS_ENABLED=true` (see RUNBOOK "Periodic jobs").

### Order Status Flow
```
pending_payment → paid → packed → shipped → out_for_delivery → delivered
      │   │        ↓
      │   └──→ cancelled
      └──────→ expired   (system only: payment deadline + grace passed, or provider expiry)
```

`expired` is terminal (label "Kedaluwarsa"); see payment.md 6.4. The order keeps its stock reserved
until it is paid, cancelled or expired, so `paymentExpiry` + grace (default 10 minutes) is the
latest point at which the customer can still pay.

Status values are returned in **lowercase** (e.g. `pending_payment`, not `PENDING_PAYMENT`).

### Error Cases

| HTTP | Code | Description |
|------|------|-------------|
| 400 | `BAD_REQUEST` | Missing or invalid field (cartId, shippingAddressId, shippingService, paymentMethod) |
| 400 | `BAD_REQUEST` | `paymentMethod` is not in the allowed enum |
| 400 | `SHIPPING_SERVICE_INVALID` | `shippingService` has no courier prefix, or the courier or service is unknown (`details: {shippingService}`) |
| 400 | `BAD_REQUEST` | The shipping address has an empty city |
| 400 | `BAD_REQUEST` | `cartId` or `shippingAddressId` is not a valid UUID |
| 401 | `UNAUTHORIZED` | Missing or invalid auth token |
| 409 | `PRODUCT_UNAVAILABLE` | A cart line's product is no longer published (`details: {productId, slug}`) |
| 409 | `CONFLICT` | Lost a row-lock race (deadlock, lock timeout, serialization failure) with another checkout or an admin catalog write; nothing was committed, retry (`details: {retryable: true}`) |
| 409 | `SHIPPING_COST_CHANGED` | `shippingCost` was sent and differs from the server's quote; nothing was ordered. `details: {expected, actual}`: `expected` is the value the client sent, `actual` the server rate. Re-quote and show the new price. Negative values are refused the same way. |
| 409 | `ORDER_TOTAL_NOT_PAYABLE` | The computed total is 0 or less (for example a voucher covering everything); no order is written (`details: {total}`) |
| 502 | `SHIPPING_UNAVAILABLE` | The shipping provider failed; retry (`details: {retryable: true}`) |
| 503 | `UNAVAILABLE` | No shipping provider is configured |
| 500 | `INTERNAL` | `shippingAddressId` does not exist or belongs to another user |
| 500 | `INTERNAL` | Cart is empty or does not belong to the user |
| 500 | `INTERNAL` | Tenant context missing |

### Checkout draft

`POST /api/v1/checkout/draft` takes the same body and returns the totals the order would get. Shipping is quoted on the server exactly as above, but `shippingCost` is ignored (the draft never answers `SHIPPING_COST_CHANGED`), so it always returns the current rate. `data.shippingOption` is `{id, courier, service, etd, cost}`: `id` echoes the request's `shippingService`, `service` is the quoted provider service (e.g. `REG`), and `cost` is the server rate (also `data.totals.shipping`). A total of 0 or less is returned as is; `POST /checkout` then refuses it with `ORDER_TOTAL_NOT_PAYABLE`. Errors: `400 SHIPPING_SERVICE_INVALID`, `400 BAD_REQUEST` (empty address city), `502 SHIPPING_UNAVAILABLE`, `503 UNAVAILABLE`.

### Idempotency-Key

`POST /api/v1/checkout` and `POST /api/v1/checkout/draft` accept an optional `Idempotency-Key` request header (also accepted on `POST /payments/intent` and the cart write routes):

- Same key while the first request is still in flight, or after it succeeded (status < 400): `409 IDEMPOTENT_REPLAY` (`{"error":{"code":"IDEMPOTENT_REPLAY","message":"duplicate request"}}`); the handler does not run again. The key is kept for `IDEMPOTENCY_TTL_SEC` (default 600 s).
- A non-2xx response (or a server panic) releases the key, so a retry with the same key reaches the handler again.
- If the idempotency store (Redis) is unavailable the request is served **without** idempotency rather than failing (fail open; logged and counted in `toko_idempotency_fail_open_total`).
- The server key is the hash of the header value only (not scoped to user, tenant or path), so clients must make keys unique, e.g. `<purpose>:<resourceId>:<uuid>`.
- **Known gap on `POST /checkout`:** if the order commit succeeded server-side but the client observed an error (connection drop, or a post-commit failure reported as 5xx), the key is released, so a retry with the same key may create a second order, exactly as a retry without a key does today.

| HTTP | Code | Description |
|------|------|-------------|
| 409 | `IDEMPOTENT_REPLAY` | A request with the same `Idempotency-Key` is still in flight or already succeeded |
