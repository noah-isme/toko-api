#!/bin/bash
set -e
BASE_URL="${BASE_URL:-http://localhost:8080/api/v1}"
# Health probes live outside /api/v1 on the same host.
HEALTH_URL="${BASE_URL%/api/v1}"
# Voucher used by the cart steps; must exist in the target database.
# Set VOUCHER_CODE="" to skip the voucher steps on an unseeded database.
VOUCHER_CODE="${VOUCHER_CODE-DISC20}"
# Double-submit CSRF pair for unauthenticated mutating calls (bearer calls are
# exempt, see internal/security/csrf.go). Any matching header/cookie value works.
CSRF=(-H "X-CSRF-Token: verify-csrf" -H "Cookie: X-CSRF-Token=verify-csrf")
EMAIL="verify_$(date +%s)@test.com"
PASSWORD="Password123!"

# Helper function
check() {
    local name="$1"
    local expected="$2"
    local actual="$3"
    if [ "$actual" -eq "$expected" ]; then
        echo "PASS"
    else
        echo "FAIL (expected $expected, got $actual)"
        exit 1
    fi
}

echo "=== COMPLETE API VERIFICATION ==="
echo ""

# =====================
# 1. AUTHENTICATION
# =====================
echo ">>> 1. AUTHENTICATION"
echo -n "  Register... "
REG_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/auth/register "${CSRF[@]}" \
  -H "Content-Type: application/json" \
  -d "{\"name\": \"Verify User\", \"email\": \"$EMAIL\", \"password\": \"$PASSWORD\"}")
REG_CODE=$(echo "$REG_RES" | tail -n1)
check "Register" 201 $REG_CODE

echo -n "  Login... "
LOGIN_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/auth/login "${CSRF[@]}" \
  -H "Content-Type: application/json" \
  -d "{\"email\": \"$EMAIL\", \"password\": \"$PASSWORD\"}")
LOGIN_BODY=$(echo "$LOGIN_RES" | head -n1)
LOGIN_CODE=$(echo "$LOGIN_RES" | tail -n1)
check "Login" 200 $LOGIN_CODE
TOKEN=$(echo $LOGIN_BODY | jq -r '.data.accessToken')

echo -n "  Get Me... "
ME_RES=$(curl -s -w "\n%{http_code}" -X GET $BASE_URL/auth/me -H "Authorization: Bearer $TOKEN")
ME_CODE=$(echo "$ME_RES" | tail -n1)
check "Get Me" 200 $ME_CODE

echo -n "  Refresh Token... "
REFRESH_RES=$(curl -s -w "\n%{http_code}" --max-time 5 -X POST $BASE_URL/auth/refresh "${CSRF[@]}")
REFRESH_CODE=$(echo "$REFRESH_RES" | tail -n1)
# Refresh requires cookie, so 401 is expected without it. Just verify endpoint exists.
if [ "$REFRESH_CODE" -eq 200 ] || [ "$REFRESH_CODE" -eq 401 ]; then echo "PASS (endpoint exists)"; else echo "FAIL ($REFRESH_CODE)"; exit 1; fi

# =====================
# 2. CATALOG
# =====================
echo ""
echo ">>> 2. CATALOG"
echo -n "  List Categories... "
CAT_RES=$(curl -s -w "\n%{http_code}" "$BASE_URL/categories")
CAT_CODE=$(echo "$CAT_RES" | tail -n1)
check "Categories" 200 $CAT_CODE

echo -n "  List Brands... "
BRAND_RES=$(curl -s -w "\n%{http_code}" "$BASE_URL/brands")
BRAND_CODE=$(echo "$BRAND_RES" | tail -n1)
check "Brands" 200 $BRAND_CODE

echo -n "  List Products... "
PROD_RES=$(curl -s -w "\n%{http_code}" "$BASE_URL/products?limit=5")
PROD_BODY=$(echo "$PROD_RES" | head -n1)
PROD_CODE=$(echo "$PROD_RES" | tail -n1)
check "Products List" 200 $PROD_CODE

SLUG=$(echo $PROD_BODY | jq -r '.data[0].slug')
PROD_ID=$(echo $PROD_BODY | jq -r '.data[0].id')

echo -n "  Product Detail ($SLUG)... "
DETAIL_RES=$(curl -s -w "\n%{http_code}" "$BASE_URL/products/$SLUG")
DETAIL_BODY=$(echo "$DETAIL_RES" | head -n1)
DETAIL_CODE=$(echo "$DETAIL_RES" | tail -n1)
check "Product Detail" 200 $DETAIL_CODE

VARIANT_ID=$(echo $DETAIL_BODY | jq -r '.data.variants[0].id // empty')

echo -n "  Related Products... "
RELATED_RES=$(curl -s -w "\n%{http_code}" "$BASE_URL/products/$SLUG/related")
RELATED_CODE=$(echo "$RELATED_RES" | tail -n1)
check "Related Products" 200 $RELATED_CODE

# =====================
# 3. ADDRESSES
# =====================
echo ""
echo ">>> 3. ADDRESSES"
echo -n "  Create Address... "
ADDR_PAYLOAD='{"label":"Home","receiverName":"Test User","phone":"08123456789","addressLine1":"Jl. Test No. 1","city":"Jakarta","postalCode":"12345","country":"Indonesia","isDefault":true}'
CREATE_ADDR_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/users/me/addresses \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d "$ADDR_PAYLOAD")
CREATE_ADDR_BODY=$(echo "$CREATE_ADDR_RES" | head -n1)
CREATE_ADDR_CODE=$(echo "$CREATE_ADDR_RES" | tail -n1)
check "Create Address" 201 $CREATE_ADDR_CODE
ADDR_ID=$(echo $CREATE_ADDR_BODY | jq -r '.data.id')

echo -n "  List Addresses... "
LIST_ADDR_RES=$(curl -s -w "\n%{http_code}" -X GET $BASE_URL/users/me/addresses -H "Authorization: Bearer $TOKEN")
LIST_ADDR_CODE=$(echo "$LIST_ADDR_RES" | tail -n1)
check "List Addresses" 200 $LIST_ADDR_CODE

# PATCH replaces omitted fields with empty values, so the city is re-sent:
# checkout now quotes shipping for the address city and refuses an empty one.
echo -n "  Update Address... "
UPDATE_ADDR_RES=$(curl -s -w "\n%{http_code}" -X PATCH "$BASE_URL/users/me/addresses/$ADDR_ID" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d '{"label":"Office","city":"Jakarta"}')
UPDATE_ADDR_CODE=$(echo "$UPDATE_ADDR_RES" | tail -n1)
check "Update Address" 200 $UPDATE_ADDR_CODE

# =====================
# 4. CART & VOUCHER
# =====================
echo ""
echo ">>> 4. CART & VOUCHER"
echo -n "  Create Cart... "
CART_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/carts "${CSRF[@]}" -H "Content-Type: application/json" -d '{}')
CART_BODY=$(echo "$CART_RES" | head -n1)
CART_CODE=$(echo "$CART_RES" | tail -n1)
check "Create Cart" 201 $CART_CODE
CART_ID=$(echo $CART_BODY | jq -r '.data.cartId')

echo -n "  Add Item... "
if [ -z "$VARIANT_ID" ]; then PAYLOAD="{\"productId\": \"$PROD_ID\", \"qty\": 2}"; else PAYLOAD="{\"productId\": \"$PROD_ID\", \"variantId\": \"$VARIANT_ID\", \"qty\": 2}"; fi
ADD_RES=$(curl -s -w "\n%{http_code}" -X POST "$BASE_URL/carts/$CART_ID/items" "${CSRF[@]}" -H "Content-Type: application/json" -d "$PAYLOAD")
ADD_CODE=$(echo "$ADD_RES" | tail -n1)
check "Add Item" 200 $ADD_CODE

echo -n "  Get Cart... "
GET_CART_RES=$(curl -s -w "\n%{http_code}" "$BASE_URL/carts/$CART_ID")
GET_CART_CODE=$(echo "$GET_CART_RES" | tail -n1)
check "Get Cart" 200 $GET_CART_CODE

ITEM_ID=$(echo "$GET_CART_RES" | head -n1 | jq -r '.data.items[0].id')

echo -n "  Update Item Qty... "
UPDATE_QTY_RES=$(curl -s -w "\n%{http_code}" -X PATCH "$BASE_URL/carts/$CART_ID/items/$ITEM_ID" "${CSRF[@]}" \
  -H "Content-Type: application/json" -d '{"qty": 1}')
UPDATE_QTY_CODE=$(echo "$UPDATE_QTY_RES" | tail -n1)
check "Update Qty" 200 $UPDATE_QTY_CODE

if [ -n "$VOUCHER_CODE" ]; then
echo -n "  Apply Voucher ($VOUCHER_CODE)... "
V_RES=$(curl -s -w "\n%{http_code}" -X POST "$BASE_URL/carts/$CART_ID/apply-voucher" "${CSRF[@]}" \
  -H "Content-Type: application/json" -d "{\"code\":\"$VOUCHER_CODE\"}")
V_CODE=$(echo "$V_RES" | tail -n1)
check "Apply Voucher" 200 $V_CODE

echo -n "  apply_unknown_voucher (expects 400 VOUCHER_INVALID)... "
UV_RES=$(curl -s -w "\n%{http_code}" -X POST "$BASE_URL/carts/$CART_ID/apply-voucher" "${CSRF[@]}" \
  -H "Content-Type: application/json" -d '{"code":"NO_SUCH_VOUCHER_CODE"}')
UV_BODY=$(echo "$UV_RES" | head -n1)
UV_CODE=$(echo "$UV_RES" | tail -n1)
UV_ERR=$(echo "$UV_BODY" | jq -r '.error.code // empty')
if [ "$UV_CODE" -ne 400 ] || [ "$UV_ERR" != "VOUCHER_INVALID" ]; then
  echo "FAIL (expected 400 VOUCHER_INVALID, got $UV_CODE $UV_ERR): $UV_BODY"; exit 1
fi
echo "PASS"

echo -n "  Remove Voucher... "
RV_RES=$(curl -s -w "\n%{http_code}" -X DELETE "$BASE_URL/carts/$CART_ID/voucher" "${CSRF[@]}")
RV_CODE=$(echo "$RV_RES" | tail -n1)
check "Remove Voucher" 200 $RV_CODE
else
echo "  Apply/Remove Voucher... SKIP (VOUCHER_CODE is empty)"
fi

echo -n "  Shipping Quote... "
SHIP_RES=$(curl -s -w "\n%{http_code}" -X POST "$BASE_URL/carts/$CART_ID/quote/shipping" "${CSRF[@]}" \
  -H "Content-Type: application/json" -d '{"destination":"Jakarta Selatan", "courier":"jne"}')
SHIP_CODE=$(echo "$SHIP_RES" | tail -n1)
check "Shipping Quote" 200 $SHIP_CODE

echo -n "  Tax Quote... "
TAX_RES=$(curl -s -w "\n%{http_code}" -X POST "$BASE_URL/carts/$CART_ID/quote/tax" "${CSRF[@]}")
TAX_CODE=$(echo "$TAX_RES" | tail -n1)
check "Tax Quote" 200 $TAX_CODE

# =====================
# 5. CHECKOUT & ORDERS
# =====================
echo ""
echo ">>> 5. CHECKOUT & ORDERS"

# Re-apply voucher for checkout
if [ -n "$VOUCHER_CODE" ]; then
  curl -s -X POST "$BASE_URL/carts/$CART_ID/apply-voucher" "${CSRF[@]}" -H "Content-Type: application/json" -d "{\"code\":\"$VOUCHER_CODE\"}" > /dev/null
fi

# Negative: a tampered shippingCost is refused (409 SHIPPING_COST_CHANGED) and
# creates no order. The mock rate for jne-reg is 15000.
echo -n "  Checkout with tampered shippingCost... "
TAMPER_PAYLOAD="{\"cartId\": \"$CART_ID\", \"shippingAddressId\": \"$ADDR_ID\", \"shippingService\": \"jne-reg\", \"shippingCost\": 1, \"paymentMethod\": \"bank_transfer\"}"
TAMPER_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/checkout \
  -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -d "$TAMPER_PAYLOAD")
TAMPER_CODE=$(echo "$TAMPER_RES" | tail -n1)
check "Tampered shippingCost" 409 $TAMPER_CODE
TAMPER_ERR=$(echo "$TAMPER_RES" | head -n1 | jq -r '.error.code // empty')
if [ "$TAMPER_ERR" != "SHIPPING_COST_CHANGED" ]; then echo "  FAIL error code: got '$TAMPER_ERR'"; exit 1; fi

echo -n "  Create Order (Checkout)... "
ORDER_PAYLOAD="{\"cartId\": \"$CART_ID\", \"shippingAddressId\": \"$ADDR_ID\", \"shippingService\": \"jne-reg\", \"shippingCost\": 15000, \"paymentMethod\": \"bank_transfer\", \"notes\": \"Please call before delivery\"}"
ORDER_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/checkout \
  -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -d "$ORDER_PAYLOAD")
ORDER_BODY=$(echo "$ORDER_RES" | head -n1)
ORDER_CODE=$(echo "$ORDER_RES" | tail -n1)
check "Create Order" 201 $ORDER_CODE
ORDER_ID=$(echo "$ORDER_BODY" | jq -r '.data.orderId')
ORDER_NUMBER=$(echo "$ORDER_BODY" | jq -r '.data.orderNumber')
ORDER_TOTAL=$(echo "$ORDER_BODY" | jq -r '.data.total')
ORDER_CURR=$(echo "$ORDER_BODY" | jq -r '.data.currency')
ORDER_PAY_METHOD=$(echo "$ORDER_BODY" | jq -r '.data.paymentMethod')
ORDER_PAY_URL=$(echo "$ORDER_BODY" | jq -r '.data.paymentUrl // empty')
echo "    orderId=$ORDER_ID orderNumber=$ORDER_NUMBER total=$ORDER_TOTAL $ORDER_CURR payMethod=$ORDER_PAY_METHOD payUrl=${ORDER_PAY_URL:-<none>}"
if echo "$ORDER_NUMBER" | grep -qE '^ORD-[0-9]{8}-[0-9]{3}$'; then
  echo "  PASS orderNumber format (ORD-YYYYMMDD-NNN)"
else
  echo "  FAIL orderNumber format: $ORDER_NUMBER"; exit 1
fi
if [ "$ORDER_PAY_METHOD" != "bank_transfer" ]; then echo "  FAIL paymentMethod echo: $ORDER_PAY_METHOD"; exit 1; fi
if [ "$ORDER_CURR" != "IDR" ]; then echo "  FAIL currency: $ORDER_CURR"; exit 1; fi

echo -n "  List Orders... "
LIST_ORDERS_RES=$(curl -s -w "\n%{http_code}" -X GET $BASE_URL/orders -H "Authorization: Bearer $TOKEN")
LIST_ORDERS_CODE=$(echo "$LIST_ORDERS_RES" | tail -n1)
check "List Orders" 200 $LIST_ORDERS_CODE
LIST_FIRST_NUM=$(echo "$LIST_ORDERS_RES" | head -n1 | jq -r '.data[0].orderNumber // empty')
if [ "$LIST_FIRST_NUM" = "$ORDER_NUMBER" ]; then
  echo "  PASS orderNumber present in list"
else
  echo "  FAIL orderNumber in list: got '$LIST_FIRST_NUM', want '$ORDER_NUMBER'"; exit 1
fi

echo -n "  Get Order Detail... "
GET_ORDER_RES=$(curl -s -w "\n%{http_code}" -X GET "$BASE_URL/orders/$ORDER_ID" -H "Authorization: Bearer $TOKEN")
GET_ORDER_CODE=$(echo "$GET_ORDER_RES" | tail -n1)
check "Get Order" 200 $GET_ORDER_CODE
GET_DETAIL_NUM=$(echo "$GET_ORDER_RES" | head -n1 | jq -r '.data.orderNumber // empty')
if [ "$GET_DETAIL_NUM" = "$ORDER_NUMBER" ]; then
  echo "  PASS orderNumber present in detail"
else
  echo "  FAIL orderNumber in detail: got '$GET_DETAIL_NUM', want '$ORDER_NUMBER'"; exit 1
fi

# =====================
# 5b. CHECKOUT WITHOUT PROVIDER (checkout_without_provider)
# =====================
# Contract (docs/contracts/checkout.md): when the payment provider cannot create
# an intent, checkout still returns 201 with status pending_payment, an empty
# paymentUrl and a null paymentExpiry; the customer retries via
# POST /payments/intent. Run against an API started with PAYMENT_PROVIDER=midtrans
# and no MIDTRANS_SERVER_KEY. Against a configured provider (paymentUrl set) the
# case is skipped, since the provider is process-wide.
echo ""
echo ">>> 5b. CHECKOUT WITHOUT PROVIDER"
NP_CART_ID=$(curl -s -X POST $BASE_URL/carts "${CSRF[@]}" -H "Content-Type: application/json" -d '{}' | jq -r '.data.cartId')
if [ -z "$VARIANT_ID" ]; then NP_ITEM="{\"productId\": \"$PROD_ID\", \"qty\": 1}"; else NP_ITEM="{\"productId\": \"$PROD_ID\", \"variantId\": \"$VARIANT_ID\", \"qty\": 1}"; fi
NP_ADD_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X POST "$BASE_URL/carts/$NP_CART_ID/items" "${CSRF[@]}" -H "Content-Type: application/json" -d "$NP_ITEM")
echo -n "  Add Item (cart $NP_CART_ID)... "
check "Add Item" 200 $NP_ADD_CODE

echo -n "  checkout_without_provider: POST /checkout... "
NP_PAYLOAD="{\"cartId\": \"$NP_CART_ID\", \"shippingAddressId\": \"$ADDR_ID\", \"shippingService\": \"jne-reg\", \"shippingCost\": 15000, \"paymentMethod\": \"bank_transfer\"}"
NP_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/checkout \
  -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -d "$NP_PAYLOAD")
NP_BODY=$(echo "$NP_RES" | head -n1)
NP_CODE=$(echo "$NP_RES" | tail -n1)
if [ "$NP_CODE" -ne 201 ]; then echo "FAIL (expected 201, got $NP_CODE): $NP_BODY"; exit 1; fi
echo "PASS"
NP_ORDER_ID=$(echo "$NP_BODY" | jq -r '.data.orderId')
NP_STATUS=$(echo "$NP_BODY" | jq -r '.data.status')
NP_URL_SET=$(echo "$NP_BODY" | jq -r '.data.paymentUrl != ""')
if [ "$NP_URL_SET" = "true" ]; then
  echo "  SKIP checkout_without_provider assertions (payment provider is configured)"
else
  if [ "$NP_STATUS" != "pending_payment" ]; then echo "  FAIL status: got '$NP_STATUS', want pending_payment"; exit 1; fi
  if [ "$(echo "$NP_BODY" | jq -r '.data.paymentUrl == ""')" != "true" ]; then echo "  FAIL paymentUrl not empty string"; exit 1; fi
  if [ "$(echo "$NP_BODY" | jq -r '.data | has("paymentExpiry") and .paymentExpiry == null')" != "true" ]; then echo "  FAIL paymentExpiry not null"; exit 1; fi
  echo "  PASS status=pending_payment paymentUrl=\"\" paymentExpiry=null (order $NP_ORDER_ID)"
  echo -n "  checkout_without_provider: GET /orders/{id}... "
  NP_GET_RES=$(curl -s -w "\n%{http_code}" -X GET "$BASE_URL/orders/$NP_ORDER_ID" -H "Authorization: Bearer $TOKEN")
  NP_GET_CODE=$(echo "$NP_GET_RES" | tail -n1)
  check "Get Order" 200 $NP_GET_CODE
  NP_GET_STATUS=$(echo "$NP_GET_RES" | head -n1 | jq -r '.data.status')
  if [ "$NP_GET_STATUS" != "pending_payment" ]; then echo "  FAIL order status: got '$NP_GET_STATUS', want pending_payment"; exit 1; fi
  echo "  PASS order still pending_payment"
fi

# =====================
# 5c. LATE RETRY AFTER EXPIRY (late_retry_after_expiry, opt-in: VERIFY_SLOW=1)
# =====================
# A payment retry after the order's stock reservation expired must be refused
# with 409 RESERVATION_EXPIRED and must cancel the order. Opt-in because it
# waits for the reservation TTL: start the API with PAYMENT_INTENT_EXPIRES_MIN=1
# (the reservation TTL is wired from it) and, to mirror the documented flow,
# PAYMENT_PROVIDER=midtrans without MIDTRANS_SERVER_KEY. No other checkout may
# run on the tenant during the wait: its sweep would cancel the order first and
# the retry would then get ORDER_NOT_PAYABLE instead.
# Run: VERIFY_SLOW=1 BASE_URL=http://localhost:58081/api/v1 ./verify_all.sh
if [ "${VERIFY_SLOW:-0}" = "1" ]; then
echo ""
echo ">>> 5c. LATE RETRY AFTER EXPIRY (VERIFY_SLOW=1)"
LR_WAIT="${VERIFY_SLOW_WAIT:-65}"
LR_CART_ID=$(curl -s -X POST $BASE_URL/carts "${CSRF[@]}" -H "Content-Type: application/json" -d '{}' | jq -r '.data.cartId')
LR_ADD_CODE=$(curl -s -o /dev/null -w "%{http_code}" -X POST "$BASE_URL/carts/$LR_CART_ID/items" "${CSRF[@]}" -H "Content-Type: application/json" -d "$NP_ITEM")
echo -n "  Add Item (cart $LR_CART_ID)... "
check "Add Item" 200 $LR_ADD_CODE
echo -n "  late_retry_after_expiry: POST /checkout... "
LR_PAYLOAD="{\"cartId\": \"$LR_CART_ID\", \"shippingAddressId\": \"$ADDR_ID\", \"shippingService\": \"jne-reg\", \"shippingCost\": 15000, \"paymentMethod\": \"bank_transfer\"}"
LR_RES=$(curl -s -w "\n%{http_code}" -X POST $BASE_URL/checkout \
  -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -d "$LR_PAYLOAD")
LR_BODY=$(echo "$LR_RES" | head -n1)
LR_CODE=$(echo "$LR_RES" | tail -n1)
if [ "$LR_CODE" -ne 201 ]; then echo "FAIL (expected 201, got $LR_CODE): $LR_BODY"; exit 1; fi
echo "PASS"
LR_ORDER_ID=$(echo "$LR_BODY" | jq -r '.data.orderId')
echo "  waiting ${LR_WAIT}s for the reservation of order $LR_ORDER_ID to expire..."
sleep "$LR_WAIT"

echo -n "  late_retry_after_expiry: POST /payments/intent... "
LR_INTENT_RES=$(curl -s -w "\n%{http_code}" -X POST "$BASE_URL/payments/intent" \
  -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" \
  -d "{\"orderId\": \"$LR_ORDER_ID\", \"channel\": \"bank_transfer\"}")
LR_INTENT_BODY=$(echo "$LR_INTENT_RES" | head -n1)
LR_INTENT_CODE=$(echo "$LR_INTENT_RES" | tail -n1)
LR_INTENT_ERR=$(echo "$LR_INTENT_BODY" | jq -r '.error.code // empty')
if [ "$LR_INTENT_CODE" -ne 409 ] || [ "$LR_INTENT_ERR" != "RESERVATION_EXPIRED" ]; then
  echo "FAIL (expected 409 RESERVATION_EXPIRED, got $LR_INTENT_CODE $LR_INTENT_ERR): $LR_INTENT_BODY"; exit 1
fi
echo "PASS (409 RESERVATION_EXPIRED)"

echo -n "  late_retry_after_expiry: GET /orders/{id}... "
LR_GET_RES=$(curl -s -w "\n%{http_code}" -X GET "$BASE_URL/orders/$LR_ORDER_ID" -H "Authorization: Bearer $TOKEN")
check "Get Order" 200 $(echo "$LR_GET_RES" | tail -n1)
LR_GET_STATUS=$(echo "$LR_GET_RES" | head -n1 | jq -r '.data.status')
if [ "$LR_GET_STATUS" != "cancelled" ]; then echo "  FAIL order status: got '$LR_GET_STATUS', want cancelled"; exit 1; fi
echo "  PASS order cancelled"

echo -n "  late_retry_after_expiry: GET /payments/{id}/status... "
LR_PAY_RES=$(curl -s -w "\n%{http_code}" -X GET "$BASE_URL/payments/$LR_ORDER_ID/status" -H "Authorization: Bearer $TOKEN")
check "Payment Status" 200 $(echo "$LR_PAY_RES" | tail -n1)
LR_PAY_STATUS=$(echo "$LR_PAY_RES" | head -n1 | jq -r '.data.status')
if [ -z "$LR_PAY_STATUS" ] || [ "$LR_PAY_STATUS" = "PENDING" ] || [ "$LR_PAY_STATUS" = "null" ]; then
  echo "  FAIL payment status: got '$LR_PAY_STATUS', want anything but PENDING"; exit 1
fi
echo "  PASS payment status $LR_PAY_STATUS (not PENDING)"
else
echo ""
echo ">>> 5c. LATE RETRY AFTER EXPIRY... SKIP (opt-in: VERIFY_SLOW=1)"
fi

# =====================
# 6. HEALTH
# =====================
echo ""
echo ">>> 6. HEALTH"
echo -n "  Liveness... "
LIVE_RES=$(curl -s -w "\n%{http_code}" "$HEALTH_URL/health/live")
LIVE_CODE=$(echo "$LIVE_RES" | tail -n1)
check "Liveness" 200 $LIVE_CODE

echo -n "  Readiness... "
READY_RES=$(curl -s -w "\n%{http_code}" "$HEALTH_URL/health/ready")
READY_CODE=$(echo "$READY_RES" | tail -n1)
check "Readiness" 200 $READY_CODE

# =====================
# CLEANUP - Delete Address (optional)
# =====================
echo ""
echo ">>> 7. CLEANUP"
echo -n "  Delete Address... "
DEL_ADDR_RES=$(curl -s -w "\n%{http_code}" -X DELETE "$BASE_URL/users/me/addresses/$ADDR_ID" -H "Authorization: Bearer $TOKEN")
DEL_ADDR_CODE=$(echo "$DEL_ADDR_RES" | tail -n1)
# 200 or 204 both acceptable
if [ "$DEL_ADDR_CODE" -eq 200 ] || [ "$DEL_ADDR_CODE" -eq 204 ]; then echo "PASS"; else echo "FAIL ($DEL_ADDR_CODE)"; exit 1; fi

echo ""
echo "=========================================="
echo ">>> ALL ENDPOINT TESTS PASSED! <<<"
echo "=========================================="
