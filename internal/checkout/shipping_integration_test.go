//go:build integration

package checkout

import (
	"context"
	"testing"
	"time"

	"github.com/noah-isme/backend-toko/internal/payment"
	"github.com/noah-isme/backend-toko/internal/pricing"
	"github.com/noah-isme/backend-toko/internal/shipping"
	"github.com/noah-isme/backend-toko/internal/tenant"
	fx "github.com/noah-isme/backend-toko/internal/testutil/pgfixture"
)

// The order and the payment intent are both priced from the server quote
// (MockClient jne REG = 15000), whatever the client claims the price was.
// Run with: TEST_DATABASE_URL=<migrated db> go test -tags integration ./internal/checkout -run ShippingIntegration
func TestShippingIntegration_OrderAndPaymentUseServerRate(t *testing.T) {
	d := fx.Open(t)
	ten := d.Tenant()
	user, _ := d.User()
	product, variant := d.Variant(ten, 10)
	cartID, addrID := d.Cart(ten, user, fx.CartLine{ProductID: product, VariantID: variant, Title: "Shirt", Qty: 3})
	ctx := tenant.WithTenant(context.Background(), fx.UUIDString(ten))

	svc := &Service{
		Q:        d.Q,
		Pool:     d.Pool,
		Shipping: shipping.NewTestQuoter(),
		PaymentSvc: &payment.Service{
			Q:         d.Q,
			Pool:      d.Pool,
			Provider:  payment.Midtrans{Stub: true, Sandbox: true},
			IntentTTL: 15 * time.Minute,
		},
		TaxBps:   1100,
		Currency: "IDR",
	}
	uid := fx.UUIDString(user)
	in := Input{
		CartID:            fx.UUIDString(cartID),
		ShippingAddressID: fx.UUIDString(addrID),
		ShippingService:   "jne-reg",
		PaymentMethod:     "bank_transfer",
	}

	// A tampered price is refused and creates nothing.
	tampered := in
	tampered.ShippingCost = int64Ptr(1)
	if _, err := svc.Create(ctx, &uid, tampered); err == nil {
		t.Fatal("Create with shippingCost 1 succeeded, want 409")
	}
	if n := d.Int(`SELECT count(*) FROM orders WHERE tenant_id = $1`, ten); n != 0 {
		t.Fatalf("orders after tampered request = %d, want 0", n)
	}

	out, err := svc.Create(ctx, &uid, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := pricing.Compute([]pricing.Item{{Qty: 3, UnitPrice: 10000}}, 0, 1100, 15000)
	if got := d.Int(`SELECT pricing_shipping FROM orders WHERE id = $1`, out.OrderID); got != 15000 {
		t.Fatalf("orders.pricing_shipping = %d, want 15000", got)
	}
	if got := d.Int(`SELECT pricing_total FROM orders WHERE id = $1`, out.OrderID); int64(got) != want.Total {
		t.Fatalf("orders.pricing_total = %d, want %d", got, want.Total)
	}
	if got := d.Int(`SELECT amount FROM payments WHERE order_id = $1`, out.OrderID); int64(got) != want.Total {
		t.Fatalf("payments.amount = %d, want %d (server shipping included)", got, want.Total)
	}
	if out.PaymentURL == "" {
		t.Fatal("stub provider returned no paymentUrl")
	}
}
