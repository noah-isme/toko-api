//go:build integration

package checkout

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// TestCancelPendingOrderRefusesNonPendingOrder: when the order already left
// PENDING_PAYMENT, CancelPendingOrder reports cancelled == false so the admin
// handler rolls back (409 ORDER_STATUS_CHANGED) instead of committing the
// reservation release it already wrote.
//
// Run: DATABASE_URL=... go test -tags integration ./internal/checkout -run Cancel
func TestCancelPendingOrderRefusesNonPendingOrder(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:8]
	tenantID, productID, variantID, orderID, resID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DELETE FROM orders WHERE tenant_id = $1`,
			`DELETE FROM products WHERE tenant_id = $1`,
			`DELETE FROM tenants WHERE id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), stmt, tenantID); err != nil {
				t.Errorf("cleanup %q: %v", stmt, err)
			}
		}
	})
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, []any{tenantID, "it-cancel-" + suffix, "cancel integration " + suffix}},
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Cancel IT', $2, 1000, $3)`, []any{productID, "it-cancel-" + suffix, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $2, 1000, 10)`, []any{variantID, productID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PAID', 2000, 2000, $2)`, []any{orderID, tenantID}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, expires_at) VALUES ($1, $2, $3, $4, $5, 2, now() + interval '10 minutes')`, []any{resID, tenantID, orderID, productID, variantID}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	cancelled, err := CancelPendingOrder(ctx, dbgen.New(pool).WithTx(tx), pgtype.UUID{Bytes: tenantID, Valid: true}, pgtype.UUID{Bytes: orderID, Valid: true})
	if err != nil {
		t.Fatalf("CancelPendingOrder: %v", err)
	}
	if cancelled {
		t.Fatal("cancelled = true for a PAID order, want false")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	var orderStatus, resStatus string
	var stock int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT status::text FROM orders WHERE id = $1),
		(SELECT status::text FROM inventory_reservations WHERE id = $2),
		(SELECT stock FROM product_variants WHERE id = $3)`, orderID, resID, variantID).Scan(&orderStatus, &resStatus, &stock); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if orderStatus != "PAID" || resStatus != "RESERVED" || stock != 10 {
		t.Fatalf("after rollback: order %s, reservation %s, stock %d; want PAID, RESERVED, 10", orderStatus, resStatus, stock)
	}
}
