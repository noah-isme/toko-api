//go:build integration

package order

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// Run: DATABASE_URL=... go test -tags integration ./internal/order -run 'Status|Cancel'

func statusTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close) // registered first, so it runs after the data cleanup
	return pool
}

// newStatusTenant inserts a fresh tenant and removes everything it owns when
// the test ends.
func newStatusTenant(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	tenantID := uuid.New()
	suffix := uuid.NewString()[:8]
	if _, err := pool.Exec(context.Background(), `INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`,
		tenantID, "it-order-status-"+suffix, "order status integration "+suffix); err != nil {
		t.Fatalf("insert tenant: %v", err)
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
	return tenantID
}

func newStatusOrder(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, $2::order_status, 1000, 1000, $3)`,
		id, status, tenantID); err != nil {
		t.Fatalf("insert order: %v", err)
	}
	return id
}

func readOrderStatus(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status::text FROM orders WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatalf("read order status: %v", err)
	}
	return status
}

func pgID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

// TestUpdateOrderStatusIfAllowedQuery runs the generated query against a real
// Postgres. Before the ::order_status cast every call failed with SQLSTATE
// 42804 (column "status" is of type order_status but expression is of type text).
func TestUpdateOrderStatusIfAllowedQuery(t *testing.T) {
	pool := statusTestPool(t)
	ctx := context.Background()
	tenantID := newStatusTenant(t, pool)
	q := dbgen.New(pool)

	paid := newStatusOrder(t, pool, tenantID, "PAID")
	if _, err := q.UpdateOrderStatusIfAllowed(ctx, dbgen.UpdateOrderStatusIfAllowedParams{ID: pgID(paid), Status: dbgen.OrderStatusPACKED}); err != nil {
		t.Fatalf("PAID -> PACKED: %v", err)
	}
	if got := readOrderStatus(t, pool, paid); got != "PACKED" {
		t.Fatalf("status after PAID -> PACKED = %s, want PACKED", got)
	}
	if _, err := q.UpdateOrderStatusIfAllowed(ctx, dbgen.UpdateOrderStatusIfAllowedParams{ID: pgID(paid), Status: dbgen.OrderStatusSHIPPED}); err != nil {
		t.Fatalf("PACKED -> SHIPPED: %v", err)
	}
	if got := readOrderStatus(t, pool, paid); got != "SHIPPED" {
		t.Fatalf("status after PACKED -> SHIPPED = %s, want SHIPPED", got)
	}

	other := newStatusOrder(t, pool, tenantID, "PAID")
	_, err := q.UpdateOrderStatusIfAllowed(ctx, dbgen.UpdateOrderStatusIfAllowedParams{ID: pgID(other), Status: dbgen.OrderStatusSHIPPED})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("PAID -> SHIPPED: want pgx.ErrNoRows (transition refused), got %v", err)
	}
	if got := readOrderStatus(t, pool, other); got != "PAID" {
		t.Fatalf("refused transition changed status to %s", got)
	}
}

// patchStatusIT drives AdminHandler.PatchStatus through a chi router with the
// tenant set in the request context exactly as the tenant middleware does.
func patchStatusIT(t *testing.T, h *AdminHandler, tenantID, orderID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.Patch("/orders/{id}/status", h.PatchStatus)
	req := httptest.NewRequest(http.MethodPatch, "/orders/"+orderID.String()+"/status", strings.NewReader(body))
	req = req.WithContext(tenant.WithTenant(req.Context(), tenantID.String()))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestPatchStatusSameTenant(t *testing.T) {
	pool := statusTestPool(t)
	tenantID := newStatusTenant(t, pool)
	orderID := newStatusOrder(t, pool, tenantID, "PAID")

	h := &AdminHandler{Q: dbgen.New(pool)}
	rr := patchStatusIT(t, h, tenantID, orderID, `{"status":"PACKED"}`)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status code = %d, want 204; body %s", rr.Code, rr.Body.String())
	}
	if got := readOrderStatus(t, pool, orderID); got != "PACKED" {
		t.Fatalf("order status = %s, want PACKED", got)
	}
}

func TestPatchStatusCrossTenantIsNotFound(t *testing.T) {
	pool := statusTestPool(t)
	owner := newStatusTenant(t, pool)
	intruder := newStatusTenant(t, pool)
	orderID := newStatusOrder(t, pool, owner, "PAID")

	h := &AdminHandler{Q: dbgen.New(pool)}
	rr := patchStatusIT(t, h, intruder, orderID, `{"status":"PACKED"}`)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404; body %s", rr.Code, rr.Body.String())
	}
	if got := readOrderStatus(t, pool, orderID); got != "PAID" {
		t.Fatalf("cross-tenant request changed status to %s", got)
	}
}

type recordedEvent struct {
	topic   string
	orderID pgtype.UUID
	payload map[string]any
}

type recordingEmitter struct{ events []recordedEvent }

func (e *recordingEmitter) Emit(_ context.Context, topic string, aggregateID pgtype.UUID, payload any) (dbgen.DomainEvent, error) {
	data, _ := payload.(map[string]any)
	e.events = append(e.events, recordedEvent{topic: topic, orderID: aggregateID, payload: data})
	return dbgen.DomainEvent{}, nil
}

type cancelFixture struct {
	orderID, paymentID uuid.UUID
	variantIDs, resIDs []uuid.UUID
}

// newCancelFixture inserts an order in orderStatus with two product variants
// (stock 10 each), one reservation of qty 2 per variant in resStatus and one
// payment in payStatus.
func newCancelFixture(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID, orderStatus, resStatus, payStatus string) cancelFixture {
	t.Helper()
	ctx := context.Background()
	f := cancelFixture{orderID: uuid.New(), paymentID: uuid.New(), variantIDs: []uuid.UUID{uuid.New(), uuid.New()}, resIDs: []uuid.UUID{uuid.New(), uuid.New()}}
	productID := uuid.New()
	slug := "it-order-cancel-" + uuid.NewString()[:8]
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO products (id, title, slug, price, tenant_id) VALUES ($1, 'Cancel IT', $2, 1000, $3)`, []any{productID, slug, tenantID}},
		{`INSERT INTO product_variants (id, product_id, price, stock) VALUES ($1, $3, 1000, 10), ($2, $3, 1000, 10)`, []any{f.variantIDs[0], f.variantIDs[1], productID}},
		{`INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, $2::order_status, 4000, 4000, $3)`, []any{f.orderID, orderStatus, tenantID}},
		{`INSERT INTO inventory_reservations (id, tenant_id, order_id, product_id, variant_id, qty, status, expires_at) VALUES
			($1, $3, $4, $5, $6, 2, $8::inventory_reservation_status, now() + interval '10 minutes'),
			($2, $3, $4, $5, $7, 2, $8::inventory_reservation_status, now() + interval '10 minutes')`,
			[]any{f.resIDs[0], f.resIDs[1], tenantID, f.orderID, productID, f.variantIDs[0], f.variantIDs[1], resStatus}},
		{`INSERT INTO payments (id, order_id, status, tenant_id) VALUES ($1, $2, $3::payment_status, $4)`, []any{f.paymentID, f.orderID, payStatus, tenantID}},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup %q: %v", s.sql, err)
		}
	}
	return f
}

func readCancelState(t *testing.T, pool *pgxpool.Pool, f cancelFixture) (order string, res []string, stock int, pay string) {
	t.Helper()
	ctx := context.Background()
	order = readOrderStatus(t, pool, f.orderID)
	for _, id := range f.resIDs {
		var s string
		if err := pool.QueryRow(ctx, `SELECT status::text FROM inventory_reservations WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("read reservation: %v", err)
		}
		res = append(res, s)
	}
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(stock), 0)::int FROM product_variants WHERE id = ANY($1)`, f.variantIDs).Scan(&stock); err != nil {
		t.Fatalf("read stock: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status::text FROM payments WHERE id = $1`, f.paymentID).Scan(&pay); err != nil {
		t.Fatalf("read payment: %v", err)
	}
	return order, res, stock, pay
}

func assertOneCanceledEvent(t *testing.T, em *recordingEmitter, orderID uuid.UUID) {
	t.Helper()
	if len(em.events) != 1 {
		t.Fatalf("emitted %d events, want 1: %+v", len(em.events), em.events)
	}
	ev := em.events[0]
	if ev.topic != "order.canceled" {
		t.Fatalf("topic = %s, want order.canceled", ev.topic)
	}
	if ev.orderID.Bytes != orderID {
		t.Fatalf("aggregate id = %x, want %s", ev.orderID.Bytes, orderID)
	}
	if ev.payload["orderId"] != orderID.String() || ev.payload["source"] != "admin" {
		t.Fatalf("payload = %+v, want orderId %s and source admin", ev.payload, orderID)
	}
}

// TestAdminCancelPendingOrderReleasesReservations: cancelling a
// PENDING_PAYMENT order releases its RESERVED stock, expires the pending
// payment and announces order.canceled once.
func TestAdminCancelPendingOrderReleasesReservations(t *testing.T) {
	pool := statusTestPool(t)
	tenantID := newStatusTenant(t, pool)
	f := newCancelFixture(t, pool, tenantID, "PENDING_PAYMENT", "RESERVED", "PENDING")
	// The fixture's stock (10 per variant) is what is left after the reservations.

	em := &recordingEmitter{}
	h := &AdminHandler{Q: dbgen.New(pool), Pool: pool, Events: em}
	rr := patchStatusIT(t, h, tenantID, f.orderID, `{"status":"CANCELLED"}`)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status code = %d, want 204; body %s", rr.Code, rr.Body.String())
	}
	order, res, stock, pay := readCancelState(t, pool, f)
	if order != "CANCELLED" {
		t.Errorf("order status = %s, want CANCELLED", order)
	}
	for i, s := range res {
		if s != "RELEASED" {
			t.Errorf("reservation %d status = %s, want RELEASED", i, s)
		}
	}
	if stock != 24 {
		t.Errorf("total stock = %d, want 24 (2 x 10 + 2 released reservations of 2)", stock)
	}
	if pay != "EXPIRED" {
		t.Errorf("payment status = %s, want EXPIRED", pay)
	}
	assertOneCanceledEvent(t, em, f.orderID)
}

// TestAdminCancelPaidOrderKeepsCommittedStock: PAID -> CANCELLED is a plain
// transition; committed stock stays committed (restock/refund are manual).
func TestAdminCancelPaidOrderKeepsCommittedStock(t *testing.T) {
	pool := statusTestPool(t)
	tenantID := newStatusTenant(t, pool)
	f := newCancelFixture(t, pool, tenantID, "PAID", "COMMITTED", "PAID")

	em := &recordingEmitter{}
	h := &AdminHandler{Q: dbgen.New(pool), Pool: pool, Events: em}
	rr := patchStatusIT(t, h, tenantID, f.orderID, `{"status":"CANCELLED"}`)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status code = %d, want 204; body %s", rr.Code, rr.Body.String())
	}
	order, res, stock, pay := readCancelState(t, pool, f)
	if order != "CANCELLED" {
		t.Errorf("order status = %s, want CANCELLED", order)
	}
	for i, s := range res {
		if s != "COMMITTED" {
			t.Errorf("reservation %d status = %s, want COMMITTED", i, s)
		}
	}
	if stock != 20 {
		t.Errorf("total stock = %d, want 20 (unchanged)", stock)
	}
	if pay != "PAID" {
		t.Errorf("payment status = %s, want PAID", pay)
	}
	assertOneCanceledEvent(t, em, f.orderID)
}
