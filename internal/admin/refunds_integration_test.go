//go:build integration

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/noah-isme/backend-toko/internal/audit"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/payment"
	"github.com/noah-isme/backend-toko/internal/tenant"
	"github.com/noah-isme/backend-toko/internal/voucher"
)

// paidProvider verifies every delivery as a PAID notification for one order,
// standing in for a provider re-sending its original settlement.
type paidProvider struct {
	orderID string
	amount  int64
}

func (p paidProvider) CreateIntent(context.Context, payment.IntentRequest) (payment.IntentResponse, error) {
	return payment.IntentResponse{}, nil
}

func (p paidProvider) VerifyWebhook(*http.Request, []byte) (payment.WebhookVerifyResult, error) {
	return payment.WebhookVerifyResult{Valid: true, OrderID: p.orderID, Amount: p.amount, Status: "PAID"}, nil
}

type topicCounter struct{ topics []string }

func (c *topicCounter) InsertDomainEvent(_ context.Context, arg dbgen.InsertDomainEventParams) (dbgen.DomainEvent, error) {
	c.topics = append(c.topics, arg.Topic)
	return dbgen.DomainEvent{ID: arg.AggregateID, Topic: arg.Topic, AggregateID: arg.AggregateID, Payload: arg.Payload}, nil
}

func (*topicCounter) MarkDomainEventDispatched(context.Context, pgtype.UUID) error { return nil }

func (*topicCounter) RecordDomainEventDispatchFailure(context.Context, dbgen.RecordDomainEventDispatchFailureParams) error {
	return nil
}

// TestRefundNeededIntegration drives the admin refund-needed list and the
// mark-refunded drain against a real Postgres, across two fresh tenants, then
// replays the original settlement webhook to prove REFUNDED is terminal.
//
// Run: DATABASE_URL=... go test -tags integration ./internal/admin -run TestRefundNeededIntegration
func TestRefundNeededIntegration(t *testing.T) {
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
	tenantA, tenantB := uuid.New(), uuid.New()
	var auditResourceIDs []string
	t.Cleanup(func() {
		bg := context.Background()
		for _, id := range auditResourceIDs {
			if _, err := pool.Exec(bg, `DELETE FROM audit_logs WHERE action = 'payment.mark_refunded' AND resource_id = $1`, id); err != nil {
				t.Errorf("cleanup audit_logs: %v", err)
			}
		}
		for _, tid := range []uuid.UUID{tenantA, tenantB} {
			for _, stmt := range []string{
				`DELETE FROM payments WHERE tenant_id = $1`,
				`DELETE FROM orders WHERE tenant_id = $1`,
				`DELETE FROM tenants WHERE id = $1`,
			} {
				if _, err := pool.Exec(bg, stmt, tid); err != nil {
					t.Errorf("cleanup %q: %v", stmt, err)
				}
			}
		}
	})
	for i, tid := range []uuid.UUID{tenantA, tenantB} {
		slug := []string{"it-refund-a-", "it-refund-b-"}[i] + suffix
		if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, tid, slug, "refund integration "+slug); err != nil {
			t.Fatalf("tenant: %v", err)
		}
	}

	base := time.Now().Add(-time.Hour)
	newOrder := func(t *testing.T, tid uuid.UUID, orderStatus string, payments ...string) (uuid.UUID, []uuid.UUID) {
		t.Helper()
		orderID := uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, $2::order_status, 2000, 2000, $3)`, orderID, orderStatus, tid); err != nil {
			t.Fatalf("order: %v", err)
		}
		ids := make([]uuid.UUID, 0, len(payments))
		for i, status := range payments {
			id := uuid.New()
			// Later payments are newer, so the last one is the order's latest.
			if _, err := pool.Exec(ctx, `INSERT INTO payments (id, order_id, provider, status, amount, tenant_id, created_at, updated_at) VALUES ($1, $2, 'midtrans', $3::payment_status, 2000, $4, $5, $5)`,
				id, orderID, status, tid, base.Add(time.Duration(i)*time.Minute)); err != nil {
				t.Fatalf("payment: %v", err)
			}
			ids = append(ids, id)
		}
		return orderID, ids
	}

	wantOrder, wantPay := newOrder(t, tenantA, "CANCELLED", "PAID")
	_, _ = newOrder(t, tenantA, "PAID", "PAID")
	_, _ = newOrder(t, tenantA, "CANCELLED", "PENDING")
	_, _ = newOrder(t, tenantA, "CANCELLED", "PAID", "EXPIRED") // older PAID, latest EXPIRED: excluded
	_, otherPay := newOrder(t, tenantB, "CANCELLED", "PAID")

	h := &OrdersHandler{Q: dbgen.New(pool), Pool: pool}
	recorder := audit.HTTPRecorder{
		Service: &audit.Service{Store: dbgen.New(pool), Enabled: true, SamplingRate: 1},
		OnError: func(err error) { t.Errorf("audit record: %v", err) },
	}
	router := chi.NewRouter()
	router.Get("/api/v1/admin/payments/refund-needed", h.ListRefundNeeded)
	router.With(RefundAuditCarrier, recorder.Middleware(audit.HTTPConfig{
		Action:          "payment.mark_refunded",
		ResourceType:    "payment",
		ResourceIDParam: "id",
		MetadataFunc:    MarkRefundedAuditMetadata,
	})).Post("/api/v1/admin/payments/{id}/mark-refunded", h.MarkRefunded)

	do := func(method, path string, tid uuid.UUID) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(tenant.WithTenant(req.Context(), tid.String()))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	list := func(t *testing.T, tid uuid.UUID) []map[string]any {
		t.Helper()
		rec := do(http.MethodGet, "/api/v1/admin/payments/refund-needed", tid)
		if rec.Code != http.StatusOK {
			t.Fatalf("list status = %d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Data       []map[string]any `json:"data"`
			Pagination struct {
				TotalItems int `json:"totalItems"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Pagination.TotalItems != len(body.Data) {
			t.Fatalf("totalItems = %d, rows = %d", body.Pagination.TotalItems, len(body.Data))
		}
		return body.Data
	}
	paymentStatus := func(t *testing.T, id uuid.UUID) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT status::text FROM payments WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("payment status: %v", err)
		}
		return s
	}

	rows := list(t, tenantA)
	if len(rows) != 1 || rows[0]["id"] != wantPay[0].String() || rows[0]["orderId"] != wantOrder.String() || rows[0]["orderStatus"] != "cancelled" {
		t.Fatalf("tenant A list = %v, want exactly payment %s (cancelled)", rows, wantPay[0])
	}

	auditResourceIDs = append(auditResourceIDs, wantPay[0].String(), otherPay[0].String())
	rec := do(http.MethodPost, "/api/v1/admin/payments/"+wantPay[0].String()+"/mark-refunded", tenantA)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"status":"refunded"`) {
		t.Fatalf("mark body = %s", rec.Body.String())
	}
	if rows := list(t, tenantA); len(rows) != 0 {
		t.Fatalf("list after mark = %v, want empty", rows)
	}
	if got := paymentStatus(t, wantPay[0]); got != "REFUNDED" {
		t.Fatalf("payment = %s, want REFUNDED", got)
	}
	var events_ int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_events WHERE payment_id = $1 AND status = 'REFUNDED' AND payload->>'event' = $2`, wantPay[0], MarkRefundedEvent).Scan(&events_); err != nil || events_ != 1 {
		t.Fatalf("admin.mark_refunded payment_events = %d (%v), want 1", events_, err)
	}
	consolidated, err := (&payment.Service{Q: dbgen.New(pool)}).ConsolidatedStatus(ctx, wantOrder.String())
	if err != nil || consolidated != "REFUNDED" {
		t.Fatalf("consolidated = %q (%v), want REFUNDED", consolidated, err)
	}
	var metaRaw []byte
	if err := pool.QueryRow(ctx, `SELECT metadata FROM audit_logs WHERE action = 'payment.mark_refunded' AND resource_id = $1 AND status = 200`, wantPay[0].String()).Scan(&metaRaw); err != nil {
		t.Fatalf("audit_logs row: %v", err)
	}
	var meta map[string]any
	_ = json.Unmarshal(metaRaw, &meta)
	if meta["tenantId"] != tenantA.String() || meta["orderId"] != wantOrder.String() || meta["amount"] != float64(2000) {
		t.Fatalf("audit metadata = %s", metaRaw)
	}

	if rec := do(http.MethodPost, "/api/v1/admin/payments/"+wantPay[0].String()+"/mark-refunded", tenantA); rec.Code != http.StatusConflict {
		t.Fatalf("second mark status = %d, want 409", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/admin/payments/"+otherPay[0].String()+"/mark-refunded", tenantA); rec.Code != http.StatusConflict && rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant mark status = %d, want 409/404", rec.Code)
	}
	if got := paymentStatus(t, otherPay[0]); got != "PAID" {
		t.Fatalf("tenant B payment = %s, want PAID (untouched)", got)
	}
	if rows := list(t, tenantB); len(rows) != 1 || rows[0]["id"] != otherPay[0].String() {
		t.Fatalf("tenant B list = %v", rows)
	}

	// Replay the original settlement after mark-refunded (replay store off):
	// 204, payment stays REFUNDED, order untouched, no refund_needed, no
	// voucher usage.
	var usagesBefore int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM voucher_usages WHERE order_id = $1`, wantOrder).Scan(&usagesBefore)
	counter := &topicCounter{}
	wh := payment.Webhook{
		Q:         dbgen.New(pool),
		Pool:      pool,
		Providers: map[string]payment.Provider{"midtrans": paidProvider{orderID: wantOrder.String(), amount: 2000}},
		Events:    &events.Bus{Store: counter},
		Voucher:   &voucher.Service{},
	}
	whRouter := chi.NewRouter()
	whRouter.Post("/api/v1/webhooks/{provider}", wh.Handle)
	whRec := httptest.NewRecorder()
	whRouter.ServeHTTP(whRec, httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/midtrans", strings.NewReader(`{"transaction_status":"settlement"}`)))
	if whRec.Code != http.StatusNoContent {
		t.Fatalf("replay status = %d body=%s", whRec.Code, whRec.Body.String())
	}
	if got := paymentStatus(t, wantPay[0]); got != "REFUNDED" {
		t.Fatalf("payment after replay = %s, want REFUNDED", got)
	}
	var orderStatus string
	if err := pool.QueryRow(ctx, `SELECT status::text FROM orders WHERE id = $1`, wantOrder).Scan(&orderStatus); err != nil || orderStatus != "CANCELLED" {
		t.Fatalf("order after replay = %s (%v), want CANCELLED", orderStatus, err)
	}
	if len(counter.topics) != 0 {
		t.Fatalf("replay emitted events %v, want none (no payment.late, no order.paid)", counter.topics)
	}
	var usagesAfter int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM voucher_usages WHERE order_id = $1`, wantOrder).Scan(&usagesAfter)
	if usagesAfter != usagesBefore {
		t.Fatalf("voucher_usages %d -> %d, want unchanged", usagesBefore, usagesAfter)
	}
	var refundedEvents int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_events WHERE payment_id = $1`, wantPay[0]).Scan(&refundedEvents)
	// The webhook records a notification for a refunded payment as a payment
	// event only (mark-refunded wrote the first one); the payment is untouched.
	if refundedEvents != 2 {
		t.Fatalf("payment_events after replay = %d, want 2 (mark-refunded + the replay recorded as an event only)", refundedEvents)
	}
}
