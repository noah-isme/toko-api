# User Endpoints

> **Last Updated:** 2026-08-07

## 5.0 Update Profile

```http
PATCH /api/v1/users/me
Authorization: Bearer <token>
Content-Type: application/json
```

**Request:** partial — send only the fields being changed. Omitting a field
leaves it unchanged; sending `"phone": ""` clears it.
```json
{
  "name": "Budi Santoso",
  "phone": "08123456789"
}
```

**Response:** `200 OK`
```json
{
  "data": {
    "id": "uuid-here",
    "name": "Budi Santoso",
    "email": "budi@example.com",
    "phone": "08123456789",
    "emailVerified": false,
    "createdAt": "2025-12-07T10:00:00Z",
    "updatedAt": "2025-12-08T09:00:00Z"
  }
}
```

**Errors:** `400 VALIDATION_ERROR` when no fields are supplied or `name` is
blank; `401 UNAUTHORIZED` without a valid token.

---

## 5.1 List Addresses

```http
GET /api/v1/users/me/addresses?page=1&limit=20
Authorization: Bearer <token>
```

**Response:** `200 OK`

```json
{
  "data": [
    {
      "id": "address-uuid",
      "label": "Home",
      "receiverName": "John Doe",
      "phone": "+6281234567890",
      "country": "Indonesia",
      "province": "DKI Jakarta",
      "city": "Jakarta Selatan",
      "postalCode": "12190",
      "addressLine1": "Jl. Sudirman No. 123",
      "addressLine2": "Apt 45B",
      "isDefault": true,
      "createdAt": "2025-11-01T00:00:00Z",
      "updatedAt": "2025-11-01T00:00:00Z"
    }
  ],
  "pagination": {
    "page": 1,
    "perPage": 20,
    "totalItems": 3
  }
}
```

---

## 5.2 Create Address

```http
POST /api/v1/users/me/addresses
Content-Type: application/json
Authorization: Bearer <token>
```

**Request:**

```json
{
  "label": "Office",
  "receiverName": "John Doe",
  "phone": "+6281234567890",
  "country": "Indonesia",
  "province": "DKI Jakarta",
  "city": "Jakarta Pusat",
  "postalCode": "10110",
  "addressLine1": "Jl. Thamrin No. 1",
  "addressLine2": "Tower A, Floor 5",
  "isDefault": false
}
```

**Response:** `201 Created`

```json
{
  "data": {
    "id": "new-address-uuid",
    "label": "Office",
    "receiverName": "John Doe",
    "phone": "+6281234567890",
    "country": "Indonesia",
    "province": "DKI Jakarta",
    "city": "Jakarta Pusat",
    "postalCode": "10110",
    "addressLine1": "Jl. Thamrin No. 1",
    "addressLine2": "Tower A, Floor 5",
    "isDefault": false,
    "createdAt": "2025-12-07T10:00:00Z",
    "updatedAt": "2025-12-07T10:00:00Z"
  }
}
```

**Validation Rules:**

- `receiverName`: required, max 100 characters
- `phone`: required, format Indonesian phone number
- `addressLine1`: required, max 255 characters
- `postalCode`: required, numeric, 5 digits

---

## 5.3 Update Address

```http
PATCH /api/v1/users/me/addresses/{addressId}
Content-Type: application/json
Authorization: Bearer <token>
```

**Request:** (semua field optional)

```json
{
  "label": "Home (Updated)",
  "isDefault": true
}
```

**Partial update semantics:**

- Only fields present in the body change. Absent fields keep their stored values, including `isDefault`
  (so `{"isDefault": true}` alone never touches the name, phone, city or address lines). `{}` is a no-op.
- `isDefault: true` clears the default flag on the user's other addresses. `isDefault: false` un-defaults
  this address. `isDefault: null` returns `400`.
- Required fields (`receiverName`, `phone`, `city`, `postalCode`, `addressLine1`) cannot be emptied: an explicit
  `""`, blank or `null` returns `400 VALIDATION_ERROR` (e.g. `city is required`) and nothing is written.
- Optional fields (`label`, `country`, `province`, `addressLine2`) can be cleared with `""` or `null`.
- Values are trimmed. A non-string value for a string field returns `400 BAD_REQUEST`.

**Response:** `200 OK`
Returns updated address object (the full merged row)

---

## 5.4 Delete Address

```http
DELETE /api/v1/users/me/addresses/{addressId}
Authorization: Bearer <token>
```

**Response:** `200 OK`

```json
{
  "data": {
    "message": "Address deleted successfully"
  }
}
```

**Notes:**

- Tidak bisa delete default address jika masih ada address lain
- Set address lain sebagai default terlebih dahulu
