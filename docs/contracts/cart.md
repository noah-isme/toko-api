# Cart Endpoints

> **Last Updated:** 2026-08-07

**Idempotency-Key.** The cart write routes (`POST /carts`, `POST /carts/{cartId}/items`, `PATCH`/`DELETE /carts/{cartId}/items/{itemId}`, `POST /carts/{cartId}/apply-voucher`, `DELETE /carts/{cartId}/voucher`, `POST /carts/{cartId}/quote/shipping`, `POST /carts/{cartId}/quote/tax`, `POST /carts/merge`) accept an optional `Idempotency-Key` header:

- Same key while the first request is still in flight, or after it succeeded (status < 400): `409 IDEMPOTENT_REPLAY` (`{"error":{"code":"IDEMPOTENT_REPLAY","message":"duplicate request"}}`); the handler does not run again. The key is kept for `IDEMPOTENCY_TTL_SEC` (default 600 s).
- A non-2xx response (or a server panic) releases the key, so a retry with the same key reaches the handler again.
- If the idempotency store (Redis) is unavailable the request is served **without** idempotency rather than failing (fail open; logged and counted in `toko_idempotency_fail_open_total`).
- The server key is the hash of the header value only (not scoped to user, tenant or path), so clients must make keys unique, e.g. `<purpose>:<resourceId>:<uuid>`.

## 3.1 Create Cart (Guest)

```http
POST /api/v1/carts
Content-Type: application/json
```

**Request:**
```json
{
  "anonId": "optional-client-generated-uuid"
}
```

**Response:** `201 Created`
```json
{
  "data": {
    "cartId": "uuid",
    "anonId": "uuid",
    "voucher": null
  }
}
```

**Notes:**
- Jika `anonId` tidak diberikan, server akan generate baru
- Simpan `cartId` dan `anonId` di localStorage untuk guest checkout
- Cart expired setelah 7 hari tidak aktif

---

## 3.2 Get Cart

```http
GET /api/v1/carts/{cartId}
```

**Response:** `200 OK`
```json
{
  "data": {
    "id": "cart-uuid",
    "anonId": "anon-uuid",
    "voucher": "DISC20",
    "items": [
      {
        "id": "item-uuid",
        "productId": "product-uuid",
        "variantId": "variant-uuid",
        "title": "Samsung Galaxy S24",
        "slug": "samsung-galaxy-s24",
        "qty": 2,
        "unitPrice": 12000000,
        "subtotal": 24000000
      }
    ],
    "pricing": {
      "subtotal": 24000000,
      "discount": 4800000,
      "tax": 1920000,
      "shipping": 15000,
      "total": 21135000
    },
    "currency": "IDR"
  }
}
```

---

## 3.3 Add Item to Cart

```http
POST /api/v1/carts/{cartId}/items
Content-Type: application/json
Authorization: Bearer <token> (optional untuk guest)
```

**Request:**
```json
{
  "productId": "product-uuid",
  "variantId": "variant-uuid",
  "qty": 1
}
```

**Response:** `200 OK`
Returns updated cart (sama dengan Get Cart response)

**Error Cases:**
- `OUT_OF_STOCK`: Qty melebihi stock available
- `CART_EXPIRED`: Cart sudah expired
- `NOT_FOUND`: Product/variant tidak ditemukan

---

## 3.4 Update Cart Item Quantity

```http
PATCH /api/v1/carts/{cartId}/items/{itemId}
Content-Type: application/json
```

**Request:**
```json
{
  "qty": 3
}
```

**Response:** `200 OK`
Returns updated cart

---

## 3.5 Remove Cart Item

```http
DELETE /api/v1/carts/{cartId}/items/{itemId}
```

**Response:** `200 OK`
Returns updated cart

---

## 3.6 Apply Voucher

```http
POST /api/v1/carts/{cartId}/apply-voucher
Content-Type: application/json
```

**Request:**
```json
{
  "code": "DISC20"
}
```

**Response:** `200 OK`
```json
{
  "data": {
    "discount": 4800000
  }
}
```

**Error Cases:**
- `VOUCHER_INVALID`: Voucher tidak ditemukan, expired, atau sudah habis
- `VOUCHER_MIN_SPEND`: Subtotal tidak memenuhi minimum pembelian
- `VOUCHER_ALREADY_USED`: User sudah menggunakan voucher (jika ada limit per user)
- Kode yang tidak dikenal atau milik tenant lain dijawab `400 VOUCHER_INVALID` (`voucher tidak ditemukan`). Voucher bersifat per tenant; kode dari tenant lain diperlakukan sama dengan kode yang tidak ada, dan checkout mengabaikannya (diskon 0).

---

## 3.7 Remove Voucher

```http
DELETE /api/v1/carts/{cartId}/voucher
```

**Response:** `200 OK`
```json
{
  "data": {
    "voucher": null
  }
}
```

---

## 3.8 Get Shipping Quote

```http
POST /api/v1/carts/{cartId}/quote/shipping
Content-Type: application/json
```

**Request:**
```json
{
  "destination": "Jakarta Selatan",
  "courier": "jne"
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `destination` | string | Yes | Destination city. |
| `courier` | string | Yes | One of the supported couriers below. There is no default: an empty or unsupported courier is `400 BAD_REQUEST` (it no longer falls back to `jne`). |
| `weightGram` | integer | No | **Deprecated and ignored.** The package weight is a server setting, so the quote matches what checkout charges. |

Rates come from the same server-side quoter (15-minute cache) that `POST /checkout` and `POST /checkout/draft` use. To check out, send `shippingService` = `<courier>-<service>` lower-cased (for example `jne` + `REG` = `jne-reg`); the cost of that service is what checkout charges.

**Response:** `200 OK`
```json
{
  "data": [
    {
      "service": "REG",
      "description": "Regular Service",
      "cost": 15000,
      "etd": "2-3 days",
      "note": ""
    },
    {
      "service": "YES",
      "description": "Yakin Esok Sampai",
      "cost": 35000,
      "etd": "1 day",
      "note": ""
    }
  ]
}
```

**Errors:** `400 BAD_REQUEST` (missing destination, empty or unsupported courier, invalid cart id), `404 NOT_FOUND` (cart), `502 SHIPPING_ERROR` (provider failure), `503 UNAVAILABLE` (no shipping provider configured).

**Supported Couriers:**
- `jne` - JNE
- `pos` - Pos Indonesia
- `tiki` - TIKI
- `sicepat` - SiCepat
- `jnt` - J&T Express

---

## 3.9 Get Tax Quote

```http
POST /api/v1/carts/{cartId}/quote/tax
```

**Response:** `200 OK`
```json
{
  "data": {
    "tax": 1920000
  }
}
```

**Note:** Tax rate = 10% (1000 basis points)

---

## 3.10 Merge Guest Cart to User Cart

```http
POST /api/v1/carts/merge
Content-Type: application/json
Authorization: Bearer <token>
```

**Request:**
```json
{
  "cartId": "guest-cart-uuid"
}
```

**Response:** `200 OK`
```json
{
  "data": {
    "cartId": "user-cart-uuid"
  }
}
```

**Notes:**
- Gunakan endpoint ini setelah user login
- Guest cart akan di-merge ke user cart
- Duplicate items akan di-increment quantity-nya
