//go:build integration

package payment

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
)

// staleOrderStore wraps the real store so that the in-transaction order read
// reports PENDING_PAYMENT although the row is already CANCELLED, simulating an
// admin cancel that lands between the read and the conditional transition.
type staleOrderStore struct{ pgWebhookStore }

func (s staleOrderStore) Begin(ctx context.Context) (webhookTx, error) {
	tx, err := s.pgWebhookStore.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return staleOrderTx{tx}, nil
}

type staleOrderTx struct{ webhookTx }

func (t staleOrderTx) Queries() webhookQueries {
	return staleOrderQueries{webhookQueries: t.webhookTx.Queries(), staleUsed: new(bool)}
}

type staleOrderQueries struct {
	webhookQueries
	staleUsed *bool // only the first in-transaction read is stale
}

func (q staleOrderQueries) GetOrderByID(ctx context.Context, id pgtype.UUID) (dbgen.Order, error) {
	o, err := q.webhookQueries.GetOrderByID(ctx, id)
	if !*q.staleUsed {
		*q.staleUsed = true
		o.Status = dbgen.OrderStatusPENDINGPAYMENT
	}
	return o, err
}

func (q staleOrderQueries) InSavepoint(ctx context.Context, fn func(q webhookQueries) error) error {
	return q.webhookQueries.InSavepoint(ctx, func(inner webhookQueries) error {
		return fn(staleOrderQueries{webhookQueries: inner, staleUsed: q.staleUsed})
	})
}

// TestWebhookSettlementIntegration drives Webhook.Handle against a real
// Postgres for an order of a fresh (non-default) tenant, without any tenant
// header: a live reservation settles the order to PAID; a cancelled order is
// not resurrected; and a transition refused after the reservation commits
// rolls those commits back through the savepoint while the payment stays PAID.
//
// Run: DATABASE_URL=... go test -tags integration ./internal/payment -run TestWebhookSettlementIntegration
func TestWebhookSettlementIntegration(t *testing.T) {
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
	tenantID, productID, variantID := uuid.New(), uuid.New(), uuid.New()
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
		{`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, []any{tenantID, "it-webhook-" + suffix, "webhook integration " + suffix}},
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Webhook IT', $2, 1000, $3)`, []any{productID, "it-webhook-" + suffix, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $2, 1000, 10)`, []any{variantID, productID}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}

	type ids struct{ order, reservation, payment uuid.UUID }
	newOrder := func(t *testing.T, orderStatus, reservationStatus string) ids {
		t.Helper()
		o := ids{uuid.New(), uuid.New(), uuid.New()}
		for _, s := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, $2::order_status, 2000, 2000, $3)`, []any{o.order, orderStatus, tenantID}},
			{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, status, expires_at) VALUES ($1, $2, $3, $4, $5, 2, $6::inventory_reservation_status, now() + interval '10 minutes')`, []any{o.reservation, tenantID, o.order, productID, variantID, reservationStatus}},
			{`INSERT INTO payments (id, order_id, status, amount, tenant_id) VALUES ($1, $2, 'PENDING', 2000, $3)`, []any{o.payment, o.order, tenantID}},
		} {
			if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
				t.Fatalf("setup %q: %v", s.sql, err)
			}
		}
		return o
	}
	readBack := func(t *testing.T, o ids) string {
		t.Helper()
		var order, res, pay string
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT status::text FROM orders WHERE id = $1),
			(SELECT status::text FROM inventory_reservations WHERE id = $2),
			(SELECT status::text FROM payments WHERE id = $3)`, o.order, o.reservation, o.payment).Scan(&order, &res, &pay); err != nil {
			t.Fatalf("read back: %v", err)
		}
		return fmt.Sprintf("order=%s reservation=%s payment=%s", order, res, pay)
	}
	deliverStatus := func(t *testing.T, store webhookStore, o ids, status string, rec *eventRecorder) int {
		t.Helper()
		logger := zerolog.New(zerolog.NewTestWriter(t))
		h := Webhook{
			Q:         dbgen.New(pool),
			Pool:      pool,
			Providers: map[string]Provider{"midtrans": fixedProvider{orderID: o.order.String(), status: status, amount: 2000}},
			Events:    &events.Bus{Store: rec},
			Logger:    &logger,
			store:     store,
		}
		router := chi.NewRouter()
		router.Post("/api/v1/webhooks/{provider}", h.Handle)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/midtrans", strings.NewReader(`{}`)))
		return w.Code
	}
	deliver := func(t *testing.T, store webhookStore, o ids) (int, *eventRecorder) {
		t.Helper()
		rec := &eventRecorder{}
		return deliverStatus(t, store, o, "PAID", rec), rec
	}
	real := pgWebhookStore{q: dbgen.New(pool), pool: pool}

	t.Run("live reservation settles to PAID", func(t *testing.T) {
		o := newOrder(t, "PENDING_PAYMENT", "RESERVED")
		code, rec := deliver(t, real, o)
		if code != http.StatusNoContent {
			t.Fatalf("status = %d", code)
		}
		if got, want := readBack(t, o), "order=PAID reservation=COMMITTED payment=PAID"; got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		if rec.count(events.TopicOrderPaid) != 1 || rec.count(events.TopicPaymentRefundNeeded) != 0 {
			t.Fatalf("events = %v", rec.topics)
		}
	})

	t.Run("cancelled order is not resurrected", func(t *testing.T) {
		o := newOrder(t, "CANCELLED", "RELEASED")
		code, rec := deliver(t, real, o)
		if code != http.StatusNoContent {
			t.Fatalf("status = %d", code)
		}
		if got, want := readBack(t, o), "order=CANCELLED reservation=RELEASED payment=PAID"; got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		if rec.count(events.TopicPaymentRefundNeeded) != 1 || rec.count(events.TopicOrderPaid) != 0 {
			t.Fatalf("events = %v", rec.topics)
		}
	})

	t.Run("refused transition rolls back the reservation commit", func(t *testing.T) {
		o := newOrder(t, "CANCELLED", "RESERVED")
		code, rec := deliver(t, staleOrderStore{real}, o)
		if code != http.StatusNoContent {
			t.Fatalf("status = %d", code)
		}
		if got, want := readBack(t, o), "order=CANCELLED reservation=RESERVED payment=PAID"; got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		if rec.count(events.TopicPaymentRefundNeeded) != 1 || rec.count(events.TopicOrderPaid) != 0 {
			t.Fatalf("events = %v", rec.topics)
		}
		if got := rec.payloads[0]["orderStatus"]; got != "CANCELLED" {
			t.Fatalf("refund_needed orderStatus = %v, want the current CANCELLED", got)
		}
	})

	t.Run("pending after paid keeps the payment PAID and never flags a refund", func(t *testing.T) {
		o := newOrder(t, "PENDING_PAYMENT", "RESERVED")
		rec := &eventRecorder{}
		want := "order=PAID reservation=COMMITTED payment=PAID"
		for i, status := range []string{"PAID", "pending", "PAID"} {
			if code := deliverStatus(t, real, o, status, rec); code != http.StatusNoContent {
				t.Fatalf("delivery %d (%s): status = %d", i, status, code)
			}
			if got := readBack(t, o); got != want {
				t.Fatalf("after delivery %d (%s): got %s, want %s", i, status, got, want)
			}
		}
		if rec.count(events.TopicOrderPaid) != 1 || rec.count(events.TopicPaymentRefundNeeded) != 0 {
			t.Fatalf("events = %v, want exactly one order.paid and no refund_needed", rec.topics)
		}
	})
}
