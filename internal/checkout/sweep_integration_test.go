//go:build integration

package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// faultySweepQueries makes the payment lookup for failOrder run a statement
// that errors inside the current savepoint, which puts that (sub)transaction
// into the aborted 25P02 state exactly like a real query failure would.
type faultySweepQueries struct {
	sweepQueries
	failOrder pgtype.UUID
	t         *testing.T
}

func (f faultySweepQueries) GetLatestPaymentByOrderForTenant(ctx context.Context, arg dbgen.GetLatestPaymentByOrderForTenantParams) (dbgen.Payment, error) {
	if arg.OrderID.Bytes == f.failOrder.Bytes {
		inner, ok := f.sweepQueries.(txSweepQueries)
		if !ok {
			f.t.Fatalf("expected txSweepQueries inside savepoint, got %T", f.sweepQueries)
		}
		_, err := inner.tx.Exec(ctx, "SELECT 1/0")
		if err == nil {
			f.t.Fatal("expected division by zero")
		}
		return dbgen.Payment{}, err
	}
	return f.sweepQueries.GetLatestPaymentByOrderForTenant(ctx, arg)
}

func (f faultySweepQueries) InSavepoint(ctx context.Context, fn func(q sweepQueries) error) error {
	return f.sweepQueries.InSavepoint(ctx, func(q sweepQueries) error {
		return fn(faultySweepQueries{sweepQueries: q, failOrder: f.failOrder, t: f.t})
	})
}

// TestSweepSavepointIsolatesOrderFailure proves the per-order savepoint design
// against a real Postgres: a statement error while cancelling order A is
// rolled back on its own, order B is still cancelled, and the outer checkout
// transaction keeps working and commits.
//
// Run: DATABASE_URL=... go test -tags integration ./internal/checkout -run TestSweepSavepointIsolatesOrderFailure
func TestSweepSavepointIsolatesOrderFailure(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close) // registered first, so it runs after the data cleanup

	suffix := uuid.NewString()[:8]
	tenantID, productID, variantID := uuid.New(), uuid.New(), uuid.New()
	orderA, orderB := uuid.New(), uuid.New()
	resA, resB := uuid.New(), uuid.New()
	paymentB := uuid.New()

	setup := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, []any{tenantID, "it-sweep-" + suffix, "sweep integration " + suffix}},
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Sweep IT', $2, 1000, $3)`, []any{productID, "it-sweep-" + suffix, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $2, 1000, 10)`, []any{variantID, productID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PENDING_PAYMENT', 2000, 2000, $2), ($3, 'PENDING_PAYMENT', 2000, 2000, $2)`, []any{orderA, tenantID, orderB}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, expires_at) VALUES
			($1, $3, $4, $6, $7, 2, now() - interval '1 minute'),
			($2, $3, $5, $6, $7, 2, now() - interval '1 minute')`, []any{resA, resB, tenantID, orderA, orderB, productID, variantID}},
		{`INSERT INTO payments (id, order_id, status, tenant_id) VALUES ($1, $2, 'PENDING', $3)`, []any{paymentB, orderB, tenantID}},
	}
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
	for _, s := range setup {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	logger := zerolog.New(zerolog.NewTestWriter(t))
	q := faultySweepQueries{sweepQueries: newTxSweepQueries(dbgen.New(pool), tx), failOrder: pgtype.UUID{Bytes: orderA, Valid: true}, t: t}
	page, err := sweepExpiredReservations(ctx, q, &logger, pgtype.UUID{Bytes: tenantID, Valid: true}, pgtype.UUID{}, 0)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	cancelled := page.Cancelled
	// Only B was cancelled: A's cancel savepoint was rolled back.
	if len(cancelled) != 1 || cancelled[0].Bytes != orderB {
		t.Fatalf("cancelled orders = %v, want only B %s", cancelled, orderB)
	}
	// The customer's checkout continues on the same outer transaction. If the
	// failed statement had not been confined to its savepoint this would fail
	// with 25P02 (current transaction is aborted).
	if _, err := tx.Exec(ctx, `UPDATE product_variants SET stock = stock - 1 WHERE id = $1`, variantID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			t.Fatalf("outer tx unusable after sweep (SQLSTATE %s): %v", pgErr.Code, err)
		}
		t.Fatalf("outer tx unusable after sweep: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("checkout commit: %v", err)
	}

	var statusA, statusB, resStatusA, resStatusB, payStatusB string
	var stock int
	row := pool.QueryRow(ctx, `SELECT
		(SELECT status::text FROM orders WHERE id = $1),
		(SELECT status::text FROM orders WHERE id = $2),
		(SELECT status::text FROM inventory_reservations WHERE id = $3),
		(SELECT status::text FROM inventory_reservations WHERE id = $4),
		(SELECT status::text FROM payments WHERE id = $5),
		(SELECT stock FROM product_variants WHERE id = $6)`, orderA, orderB, resA, resB, paymentB, variantID)
	if err := row.Scan(&statusA, &statusB, &resStatusA, &resStatusB, &payStatusB, &stock); err != nil {
		t.Fatalf("read back: %v", err)
	}
	got := fmt.Sprintf("A=%s/%s B=%s/%s payB=%s stock=%d", statusA, resStatusA, statusB, resStatusB, payStatusB, stock)
	// A: stock released (its release savepoint committed), cancel rolled back.
	// B: released and cancelled, pending payment expired.
	// stock: 10 + 2 (A) + 2 (B) - 1 (the checkout's own write).
	want := "A=PENDING_PAYMENT/EXPIRED B=CANCELLED/EXPIRED payB=EXPIRED stock=13"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
