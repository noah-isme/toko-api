package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/pricing"
	"github.com/noah-isme/backend-toko/internal/shipping"
	"github.com/noah-isme/backend-toko/internal/tenant"
	fx "github.com/noah-isme/backend-toko/internal/testutil/pgfixture"
)

func TestInputMatchesContract(t *testing.T) {
	raw := `{"cartId":"cart-uuid","shippingAddressId":"address-uuid","shippingService":"jne-reg","shippingCost":15000,"paymentMethod":"bank_transfer","notes":"Please call before delivery"}`
	var in Input
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("unmarshal contract request: %v", err)
	}
	if in.CartID != "cart-uuid" {
		t.Errorf("cartId = %q, want cart-uuid", in.CartID)
	}
	if in.ShippingAddressID != "address-uuid" {
		t.Errorf("shippingAddressId = %q, want address-uuid", in.ShippingAddressID)
	}
	if in.ShippingService != "jne-reg" {
		t.Errorf("shippingService = %q, want jne-reg", in.ShippingService)
	}
	if in.ShippingCost == nil || *in.ShippingCost != 15000 {
		t.Errorf("shippingCost = %v, want 15000", in.ShippingCost)
	}
	if in.PaymentMethod != "bank_transfer" {
		t.Errorf("paymentMethod = %q, want bank_transfer", in.PaymentMethod)
	}
	if in.Notes == nil || *in.Notes != "Please call before delivery" {
		t.Errorf("notes = %v, want non-nil string", in.Notes)
	}
}

func TestInputShippingCostIsOptional(t *testing.T) {
	var in Input
	if err := json.Unmarshal([]byte(`{"cartId":"c","shippingAddressId":"a","shippingService":"jne-reg","paymentMethod":"bank_transfer"}`), &in); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if in.ShippingCost != nil {
		t.Fatalf("shippingCost = %v, want nil when omitted", *in.ShippingCost)
	}
	if err := json.Unmarshal([]byte(`{"shippingCost":0}`), &in); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if in.ShippingCost == nil || *in.ShippingCost != 0 {
		t.Fatalf("shippingCost = %v, want explicit 0", in.ShippingCost)
	}
}

func TestOutputMatchesContract(t *testing.T) {
	created := time.Date(2025, 12, 7, 10, 0, 0, 0, time.UTC)
	expiry := created.Add(24 * time.Hour)
	out := Output{
		OrderID:       "order-uuid",
		OrderNumber:   "ORD-20251207-001",
		Status:        "pending_payment",
		Total:         21135000,
		Currency:      "IDR",
		PaymentMethod: "bank_transfer",
		PaymentURL:    "https://payment.gateway.com/pay/xxx",
		PaymentExpiry: &expiry,
		CreatedAt:     created,
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	wantKeys := map[string]bool{
		"orderId": true, "orderNumber": true, "status": true, "total": true,
		"currency": true, "paymentMethod": true, "paymentUrl": true,
		"paymentExpiry": true, "createdAt": true,
	}
	if len(m) != len(wantKeys) {
		t.Errorf("output has %d keys, want %d (%v)", len(m), len(wantKeys), m)
	}
	for k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Errorf("missing contract key %q in output %v", k, m)
		}
	}
	if m["status"] != "pending_payment" {
		t.Errorf("status = %v, want pending_payment (lowercase)", m["status"])
	}
	if m["paymentUrl"] != "https://payment.gateway.com/pay/xxx" {
		t.Errorf("paymentUrl = %v, want the gateway url", m["paymentUrl"])
	}
	if m["paymentExpiry"] != "2025-12-08T10:00:00Z" {
		t.Errorf("paymentExpiry = %v, want 2025-12-08T10:00:00Z", m["paymentExpiry"])
	}
	if m["createdAt"] != "2025-12-07T10:00:00Z" {
		t.Errorf("createdAt = %v, want 2025-12-07T10:00:00Z", m["createdAt"])
	}
}

func TestOutputNullPaymentExpiry(t *testing.T) {
	out := Output{OrderID: "order-uuid", CreatedAt: time.Time{}}
	b, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["paymentExpiry"] != nil {
		t.Errorf("paymentExpiry = %v, want null when unset", m["paymentExpiry"])
	}
	if m["paymentUrl"] != "" {
		t.Errorf("paymentUrl = %v, want empty string when unset", m["paymentUrl"])
	}
}

func TestFormatOrderNumber(t *testing.T) {
	day := time.Date(2025, 12, 7, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		count int64
		want  string
	}{
		{0, "ORD-20251207-001"},
		{1, "ORD-20251207-002"},
		{42, "ORD-20251207-043"},
		{999, "ORD-20251207-1000"},
	}
	for _, c := range cases {
		if got := formatOrderNumber(day, c.count); got != c.want {
			t.Errorf("formatOrderNumber(%d) = %q, want %q", c.count, got, c.want)
		}
	}
}

func TestAllowedPaymentMethodsMatchContract(t *testing.T) {
	want := []string{"bank_transfer", "virtual_account", "credit_card", "ewallet_gopay", "ewallet_ovo", "ewallet_dana"}
	if len(allowedPaymentMethods) != len(want) {
		t.Errorf("allowedPaymentMethods has %d entries, want %d (%v)", len(allowedPaymentMethods), len(want), allowedPaymentMethods)
	}
	for _, m := range want {
		if _, ok := allowedPaymentMethods[m]; !ok {
			t.Errorf("contract payment method %q not in allowedPaymentMethods", m)
		}
	}
}

type fakeIntentCreator struct {
	pay   dbgen.Payment
	err   error
	calls int
}

func (f *fakeIntentCreator) CreateIntent(_ context.Context, _ string, _ int64, _, _ string) (dbgen.Payment, error) {
	f.calls++
	return f.pay, f.err
}

func TestAttachPaymentIntent(t *testing.T) {
	expiry := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name       string
		creator    *fakeIntentCreator
		wantURL    string
		wantExpiry *time.Time
		wantWarn   bool
	}{
		{
			name:     "provider error keeps order pending without payment data",
			creator:  &fakeIntentCreator{err: errors.New("midtrans server key is required")},
			wantWarn: true,
		},
		{
			name: "success with redirect and expiry",
			creator: &fakeIntentCreator{pay: dbgen.Payment{
				RedirectUrl: pgtype.Text{String: "https://pay.example/redirect", Valid: true},
				ExpiresAt:   pgtype.Timestamptz{Time: expiry, Valid: true},
			}},
			wantURL:    "https://pay.example/redirect",
			wantExpiry: &expiry,
		},
		{
			name: "success with empty redirect",
			creator: &fakeIntentCreator{pay: dbgen.Payment{
				ExpiresAt: pgtype.Timestamptz{Time: expiry, Valid: true},
			}},
			wantExpiry: &expiry,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := zerolog.New(&buf)
			out := Output{OrderID: "order-uuid", Status: "pending_payment"}
			attachPaymentIntent(context.Background(), tc.creator, &logger, &out, 150000, "bank_transfer")

			if tc.creator.calls != 1 {
				t.Fatalf("CreateIntent calls = %d, want 1", tc.creator.calls)
			}
			if out.Status != "pending_payment" {
				t.Errorf("status = %q, want pending_payment", out.Status)
			}
			if out.PaymentURL != tc.wantURL {
				t.Errorf("paymentUrl = %q, want %q", out.PaymentURL, tc.wantURL)
			}
			switch {
			case tc.wantExpiry == nil && out.PaymentExpiry != nil:
				t.Errorf("paymentExpiry = %v, want nil", *out.PaymentExpiry)
			case tc.wantExpiry != nil && (out.PaymentExpiry == nil || !out.PaymentExpiry.Equal(*tc.wantExpiry)):
				t.Errorf("paymentExpiry = %v, want %v", out.PaymentExpiry, *tc.wantExpiry)
			}
			logged := buf.String()
			if gotWarn := strings.Contains(logged, "payment intent not created"); gotWarn != tc.wantWarn {
				t.Errorf("warning logged = %v, want %v (log: %q)", gotWarn, tc.wantWarn, logged)
			}
			if tc.wantWarn && !strings.Contains(logged, `"orderId":"order-uuid"`) {
				t.Errorf("warning missing orderId: %q", logged)
			}
		})
	}

	t.Run("nil logger is safe on error", func(t *testing.T) {
		out := Output{OrderID: "order-uuid", Status: "pending_payment"}
		attachPaymentIntent(context.Background(), &fakeIntentCreator{err: errors.New("boom")}, nil, &out, 1, "bank_transfer")
		if out.PaymentURL != "" || out.PaymentExpiry != nil {
			t.Errorf("out = %+v, want empty payment fields", out)
		}
	})
}

// fakeShippingClient is the provider behind the checkout's Quoter in these
// tests: REG 15000 / YES 30000 unless rates or err are set.
type fakeShippingClient struct {
	rates []shipping.Rate
	err   error
	calls int
}

func (f *fakeShippingClient) Rates(_ context.Context, r shipping.RateReq) ([]shipping.Rate, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.rates != nil {
		return f.rates, nil
	}
	return []shipping.Rate{
		{Service: "REG", Price: 15000, ETD: "2-3", Courier: r.Courier},
		{Service: "YES", Price: 30000, ETD: "1", Courier: r.Courier},
	}, nil
}

func quoterWith(client shipping.Client) *shipping.Quoter {
	return &shipping.Quoter{Client: client, DefaultWeightGram: 1000, Couriers: []string{"jne"}}
}

func int64Ptr(v int64) *int64 { return &v }

// requireAppError checks err is an AppError with status and code and returns
// its details map (nil when it has none).
func requireAppError(t *testing.T, err error, status int, code string) map[string]any {
	t.Helper()
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("err = %v, want AppError %d %s", err, status, code)
	}
	if appErr.HTTPStatus != status || appErr.Code != code {
		t.Fatalf("AppError = %d %s (%s), want %d %s", appErr.HTTPStatus, appErr.Code, appErr.Message, status, code)
	}
	m, _ := appErr.Details.(map[string]any)
	return m
}

func TestQuoteShippingErrors(t *testing.T) {
	ctx := context.Background()
	in := func(service string, cost *int64) Input {
		return Input{ShippingService: service, ShippingCost: cost}
	}
	t.Run("nil quoter is 503", func(t *testing.T) {
		_, err := (&Service{}).quoteShipping(ctx, "t", "Jakarta", in("jne-reg", nil), true)
		requireAppError(t, err, http.StatusServiceUnavailable, "UNAVAILABLE")
	})
	t.Run("id without courier prefix is 400", func(t *testing.T) {
		svc := &Service{Shipping: quoterWith(&fakeShippingClient{})}
		_, err := svc.quoteShipping(ctx, "t", "Jakarta", in("reg", nil), true)
		requireAppError(t, err, http.StatusBadRequest, "SHIPPING_SERVICE_INVALID")
	})
	t.Run("unknown courier is 400", func(t *testing.T) {
		client := &fakeShippingClient{}
		svc := &Service{Shipping: quoterWith(client)}
		_, err := svc.quoteShipping(ctx, "t", "Jakarta", in("tiki-reg", nil), true)
		requireAppError(t, err, http.StatusBadRequest, "SHIPPING_SERVICE_INVALID")
		if client.calls != 0 {
			t.Fatalf("provider called %d times for an unknown courier", client.calls)
		}
	})
	t.Run("unknown service is 400", func(t *testing.T) {
		svc := &Service{Shipping: quoterWith(&fakeShippingClient{})}
		_, err := svc.quoteShipping(ctx, "t", "Jakarta", in("jne-oke", nil), true)
		requireAppError(t, err, http.StatusBadRequest, "SHIPPING_SERVICE_INVALID")
	})
	t.Run("provider error is retryable 502", func(t *testing.T) {
		svc := &Service{Shipping: quoterWith(&fakeShippingClient{err: errors.New("rajaongkir down")})}
		_, err := svc.quoteShipping(ctx, "t", "Jakarta", in("jne-reg", int64Ptr(15000)), true)
		det := requireAppError(t, err, http.StatusBadGateway, "SHIPPING_UNAVAILABLE")
		if det["retryable"] != true {
			t.Fatalf("details = %v, want retryable true", det)
		}
	})
	t.Run("differing cost is 409 with expected and actual", func(t *testing.T) {
		svc := &Service{Shipping: quoterWith(&fakeShippingClient{})}
		_, err := svc.quoteShipping(ctx, "t", "Jakarta", in("jne-reg", int64Ptr(0)), true)
		det := requireAppError(t, err, http.StatusConflict, "SHIPPING_COST_CHANGED")
		if det["expected"] != int64(0) || det["actual"] != int64(15000) {
			t.Fatalf("details = %v, want expected 0 actual 15000", det)
		}
	})
	t.Run("draft ignores a differing cost", func(t *testing.T) {
		svc := &Service{Shipping: quoterWith(&fakeShippingClient{})}
		rate, err := svc.quoteShipping(ctx, "t", "Jakarta", in("jne-reg", int64Ptr(1)), false)
		if err != nil || rate.Price != 15000 {
			t.Fatalf("rate = %+v, err = %v; want 15000", rate, err)
		}
	})
	t.Run("matching or omitted cost uses the quote", func(t *testing.T) {
		svc := &Service{Shipping: quoterWith(&fakeShippingClient{})}
		for _, cost := range []*int64{nil, int64Ptr(30000)} {
			rate, err := svc.quoteShipping(ctx, "t", "Jakarta", in("jne-yes", cost), true)
			if err != nil || rate.Price != 30000 || rate.Service != "YES" || rate.Courier != "jne" || rate.ETD != "1" {
				t.Fatalf("rate = %+v, err = %v; want jne YES 30000", rate, err)
			}
		}
	})
}

// ---- Postgres-backed acceptance tests (skip unless TEST_DATABASE_URL is set) ----

type checkoutEnv struct {
	d       *fx.DB
	ctx     context.Context
	svc     *Service
	client  *fakeShippingClient
	tenant  pgtype.UUID
	user    string
	cart    string
	address string
	variant pgtype.UUID
}

// newCheckoutEnv seeds a cart of 2 x 10000 with a Jakarta address, and a
// checkout whose Quoter prices REG at 15000 through a fake provider.
func newCheckoutEnv(t *testing.T) *checkoutEnv {
	t.Helper()
	d := fx.Open(t)
	ten := d.Tenant()
	user, _ := d.User()
	product, variant := d.Variant(ten, 10)
	cartID, addrID := d.Cart(ten, user, fx.CartLine{ProductID: product, VariantID: variant, Title: "Shirt", Qty: 2})
	client := &fakeShippingClient{}
	return &checkoutEnv{
		d:       d,
		ctx:     tenant.WithTenant(context.Background(), fx.UUIDString(ten)),
		svc:     &Service{Q: d.Q, Pool: d.Pool, Shipping: quoterWith(client), TaxBps: 1100, Currency: "IDR"},
		client:  client,
		tenant:  ten,
		user:    fx.UUIDString(user),
		cart:    fx.UUIDString(cartID),
		address: fx.UUIDString(addrID),
		variant: variant,
	}
}

func (e *checkoutEnv) input(cost *int64) Input {
	return Input{CartID: e.cart, ShippingAddressID: e.address, ShippingService: "jne-reg", ShippingCost: cost, PaymentMethod: "bank_transfer"}
}

func (e *checkoutEnv) requireNoOrder(t *testing.T) {
	t.Helper()
	if n := e.d.Int(`SELECT count(*) FROM orders WHERE tenant_id = $1`, e.tenant); n != 0 {
		t.Fatalf("orders = %d, want 0", n)
	}
	if n := e.d.Int(`SELECT count(*) FROM inventory_reservations WHERE tenant_id = $1`, e.tenant); n != 0 {
		t.Fatalf("inventory reservations = %d, want 0", n)
	}
	if got := e.d.Stock(e.variant); got != 10 {
		t.Fatalf("stock = %d, want 10 (nothing reserved)", got)
	}
}

func TestCreateRefusesTamperedShippingCost(t *testing.T) {
	e := newCheckoutEnv(t)
	_, err := e.svc.Create(e.ctx, &e.user, e.input(int64Ptr(0)))
	det := requireAppError(t, err, http.StatusConflict, "SHIPPING_COST_CHANGED")
	if det["expected"] != int64(0) || det["actual"] != int64(15000) {
		t.Fatalf("details = %v", det)
	}
	e.requireNoOrder(t)
}

func TestCreatePricesShippingFromServerQuote(t *testing.T) {
	e := newCheckoutEnv(t)
	out, err := e.svc.Create(e.ctx, &e.user, e.input(nil))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := pricing.Compute([]pricing.Item{{Qty: 2, UnitPrice: 10000}}, 0, 1100, 15000)
	var shippingCost, total int64
	var option []byte
	if err := e.d.Pool.QueryRow(e.ctx, `SELECT pricing_shipping, pricing_total, shipping_option FROM orders WHERE id = $1`, out.OrderID).
		Scan(&shippingCost, &total, &option); err != nil {
		t.Fatalf("load order: %v", err)
	}
	if shippingCost != 15000 {
		t.Fatalf("pricing_shipping = %d, want 15000", shippingCost)
	}
	if total != want.Total || out.Total != want.Total {
		t.Fatalf("total = %d (response %d), want pricing.Compute total %d", total, out.Total, want.Total)
	}
	var opt map[string]any
	if err := json.Unmarshal(option, &opt); err != nil {
		t.Fatalf("decode shipping_option: %v", err)
	}
	if opt["courier"] != "jne" || opt["service"] != "REG" || opt["etd"] != "2-3" || opt["cost"] != float64(15000) {
		t.Fatalf("shipping_option = %v, want courier jne, service REG, etd 2-3, cost 15000", opt)
	}
}

func TestDraftTotalsEqualCreatedOrderTotals(t *testing.T) {
	e := newCheckoutEnv(t)
	draft, err := e.svc.CreateDraft(e.ctx, &e.user, e.input(nil))
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if draft.ShippingOption.Cost != 15000 || draft.ShippingOption.ETD != "2-3" || draft.ShippingOption.Courier != "jne" || draft.ShippingOption.Service != "REG" {
		t.Fatalf("draft shipping option = %+v, want the quoted jne REG 15000 2-3", draft.ShippingOption)
	}
	out, err := e.svc.Create(e.ctx, &e.user, e.input(int64Ptr(draft.ShippingOption.Cost)))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	var got DraftTotals
	if err := e.d.Pool.QueryRow(e.ctx, `SELECT pricing_subtotal, pricing_discount, pricing_tax, pricing_shipping, pricing_total FROM orders WHERE id = $1`, out.OrderID).
		Scan(&got.Subtotal, &got.Discount, &got.Tax, &got.Shipping, &got.Total); err != nil {
		t.Fatalf("load order: %v", err)
	}
	if got != draft.Totals {
		t.Fatalf("order totals %+v != draft totals %+v", got, draft.Totals)
	}
}

func TestCreateProviderErrorNeverCreatesOrder(t *testing.T) {
	e := newCheckoutEnv(t)
	e.client.err = errors.New("rajaongkir: status 500")
	for _, cost := range []*int64{nil, int64Ptr(15000)} {
		_, err := e.svc.Create(e.ctx, &e.user, e.input(cost))
		requireAppError(t, err, http.StatusBadGateway, "SHIPPING_UNAVAILABLE")
	}
	_, err := e.svc.CreateDraft(e.ctx, &e.user, e.input(nil))
	requireAppError(t, err, http.StatusBadGateway, "SHIPPING_UNAVAILABLE")
	e.requireNoOrder(t)
}

func TestCreateRefusesZeroTotal(t *testing.T) {
	e := newCheckoutEnv(t)
	e.client.rates = []shipping.Rate{{Service: "REG", Price: 0, ETD: "2-3"}}
	if _, err := e.d.Pool.Exec(e.ctx, `UPDATE cart_items SET unit_price = 0, subtotal = 0 WHERE cart_id = $1`, e.cart); err != nil {
		t.Fatalf("zero cart prices: %v", err)
	}
	_, err := e.svc.Create(e.ctx, &e.user, e.input(nil))
	requireAppError(t, err, http.StatusConflict, "ORDER_TOTAL_NOT_PAYABLE")
	e.requireNoOrder(t)

	// The draft still answers with its totals so the storefront can explain.
	draft, err := e.svc.CreateDraft(e.ctx, &e.user, e.input(nil))
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if draft.Totals.Total != 0 {
		t.Fatalf("draft total = %d, want 0", draft.Totals.Total)
	}
}
