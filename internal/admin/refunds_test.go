package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// refundQuerier implements the two list queries; every other Querier method
// panics through the nil embedded interface.
type refundQuerier struct {
	dbgen.Querier
	total      int64
	rows       []dbgen.AdminListRefundNeededPaymentsRow
	countTen   pgtype.UUID
	listParams dbgen.AdminListRefundNeededPaymentsParams
}

func (q *refundQuerier) AdminCountRefundNeededPayments(_ context.Context, tenantID pgtype.UUID) (int64, error) {
	q.countTen = tenantID
	return q.total, nil
}

func (q *refundQuerier) AdminListRefundNeededPayments(_ context.Context, arg dbgen.AdminListRefundNeededPaymentsParams) ([]dbgen.AdminListRefundNeededPaymentsRow, error) {
	q.listParams = arg
	return q.rows, nil
}

// refundTxStub stands in for one transaction: it records which seam each
// write went through and whether the tx committed.
type refundTxStub struct {
	id        int
	calls     []string
	markErr   error
	eventErr  error
	row       dbgen.AdminMarkPaymentRefundedRow
	gotMark   dbgen.AdminMarkPaymentRefundedParams
	gotEvent  dbgen.InsertPaymentEventParams
	txOfCalls []int
}

func (s *refundTxStub) AdminMarkPaymentRefunded(_ context.Context, arg dbgen.AdminMarkPaymentRefundedParams) (dbgen.AdminMarkPaymentRefundedRow, error) {
	s.calls = append(s.calls, "mark")
	s.txOfCalls = append(s.txOfCalls, s.id)
	s.gotMark = arg
	return s.row, s.markErr
}

func (s *refundTxStub) InsertPaymentEvent(_ context.Context, arg dbgen.InsertPaymentEventParams) error {
	s.calls = append(s.calls, "event")
	s.txOfCalls = append(s.txOfCalls, s.id)
	s.gotEvent = arg
	return s.eventErr
}

type txRecorder struct {
	begins, commits, rollbacks int
	stub                       *refundTxStub
}

func (r *txRecorder) run(_ context.Context, fn func(q refundTxQueries) error) error {
	r.begins++
	r.stub.id = r.begins
	if err := fn(r.stub); err != nil {
		r.rollbacks++
		return err
	}
	r.commits++
	return nil
}

func refundPgID(t *testing.T) (pgtype.UUID, string) {
	t.Helper()
	u := uuid.New()
	return pgtype.UUID{Bytes: u, Valid: true}, u.String()
}

func TestListRefundNeededMapsRowsAndPaginates(t *testing.T) {
	tenantPG, tenantStr := refundPgID(t)
	payID, payStr := refundPgID(t)
	orderID, orderStr := refundPgID(t)
	paidAt := time.Date(2026, 10, 1, 8, 30, 0, 0, time.UTC)
	q := &refundQuerier{total: 3, rows: []dbgen.AdminListRefundNeededPaymentsRow{{
		ID:          payID,
		OrderID:     orderID,
		OrderNumber: pgtype.Text{String: "ORD-1", Valid: true},
		Provider:    pgtype.Text{String: "midtrans", Valid: true},
		Amount:      pgtype.Int8{Int64: 150000, Valid: true},
		OrderStatus: dbgen.OrderStatusCANCELLED,
		PaidAt:      pgtype.Timestamptz{Time: paidAt, Valid: true},
		Email:       pgtype.Text{String: "buyer@example.com", Valid: true},
	}}}
	h := &OrdersHandler{Q: q}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/payments/refund-needed?page=2&limit=1", nil)
	req = req.WithContext(tenant.WithTenant(req.Context(), tenantStr))
	rec := httptest.NewRecorder()
	h.ListRefundNeeded(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if q.countTen != tenantPG || q.listParams.TenantID != tenantPG {
		t.Fatalf("queries not scoped to the request tenant")
	}
	if q.listParams.LimitValue != 1 || q.listParams.OffsetValue != 1 {
		t.Fatalf("limit/offset = %d/%d, want 1/1", q.listParams.LimitValue, q.listParams.OffsetValue)
	}
	var body struct {
		Data       []map[string]any `json:"data"`
		Pagination struct {
			Page       int `json:"page"`
			PerPage    int `json:"perPage"`
			TotalItems int `json:"totalItems"`
		} `json:"pagination"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Pagination.Page != 2 || body.Pagination.PerPage != 1 || body.Pagination.TotalItems != 3 {
		t.Fatalf("pagination = %+v", body.Pagination)
	}
	if len(body.Data) != 1 {
		t.Fatalf("data = %v", body.Data)
	}
	want := map[string]any{
		"id": payStr, "orderId": orderStr, "orderNumber": "ORD-1", "provider": "midtrans",
		"amount": float64(150000), "orderStatus": "cancelled", "paidAt": paidAt.Format(timeLayout),
		"customerEmail": "buyer@example.com",
	}
	for k, v := range want {
		if body.Data[0][k] != v {
			t.Fatalf("%s = %v, want %v (row %v)", k, body.Data[0][k], v, body.Data[0])
		}
	}
}

func markRefundedRequest(h *OrdersHandler, tenantStr, paymentID string) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	router.With(RefundAuditCarrier).Post("/api/v1/admin/payments/{id}/mark-refunded", h.MarkRefunded)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/payments/"+paymentID+"/mark-refunded", nil)
	req = req.WithContext(tenant.WithTenant(req.Context(), tenantStr))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestMarkRefundedUpdatesAndRecordsEventInOneTx(t *testing.T) {
	tenantPG, tenantStr := refundPgID(t)
	payID, payStr := refundPgID(t)
	orderID, orderStr := refundPgID(t)
	stub := &refundTxStub{row: dbgen.AdminMarkPaymentRefundedRow{
		ID: payID, OrderID: orderID, Status: dbgen.PaymentStatusREFUNDED, Amount: pgtype.Int8{Int64: 150000, Valid: true},
	}}
	txr := &txRecorder{stub: stub}
	h := &OrdersHandler{runRefundTx: txr.run}

	rec := markRefundedRequest(h, tenantStr, payStr)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if txr.begins != 1 || txr.commits != 1 || txr.rollbacks != 0 {
		t.Fatalf("tx begins=%d commits=%d rollbacks=%d, want one committed tx", txr.begins, txr.commits, txr.rollbacks)
	}
	if len(stub.calls) != 2 || stub.calls[0] != "mark" || stub.calls[1] != "event" || stub.txOfCalls[0] != stub.txOfCalls[1] {
		t.Fatalf("calls = %v in txs %v, want mark then event in the same tx", stub.calls, stub.txOfCalls)
	}
	if stub.gotMark.ID != payID || stub.gotMark.TenantID != tenantPG {
		t.Fatalf("mark params = %+v", stub.gotMark)
	}
	if stub.gotEvent.PaymentID != payID || stub.gotEvent.Status != dbgen.PaymentStatusREFUNDED {
		t.Fatalf("event params = %+v", stub.gotEvent)
	}
	var payload map[string]any
	if err := json.Unmarshal(stub.gotEvent.Payload, &payload); err != nil || payload["event"] != MarkRefundedEvent || payload["orderId"] != orderStr {
		t.Fatalf("event payload = %s (%v)", stub.gotEvent.Payload, err)
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Data["id"] != payStr || body.Data["orderId"] != orderStr || body.Data["status"] != "refunded" {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestMarkRefundedNotInSetIs409AndRollsBack(t *testing.T) {
	_, tenantStr := refundPgID(t)
	_, payStr := refundPgID(t)
	stub := &refundTxStub{markErr: pgx.ErrNoRows}
	txr := &txRecorder{stub: stub}
	h := &OrdersHandler{runRefundTx: txr.run}

	rec := markRefundedRequest(h, tenantStr, payStr)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Error.Code != "NOT_REFUNDABLE" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if txr.commits != 0 || txr.rollbacks != 1 || len(stub.calls) != 1 {
		t.Fatalf("commits=%d rollbacks=%d calls=%v, want rollback and no event", txr.commits, txr.rollbacks, stub.calls)
	}
}

func TestMarkRefundedEventFailureRollsBack(t *testing.T) {
	_, tenantStr := refundPgID(t)
	payID, payStr := refundPgID(t)
	stub := &refundTxStub{row: dbgen.AdminMarkPaymentRefundedRow{ID: payID}, eventErr: errors.New("insert failed")}
	txr := &txRecorder{stub: stub}
	h := &OrdersHandler{runRefundTx: txr.run}

	rec := markRefundedRequest(h, tenantStr, payStr)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if txr.commits != 0 || txr.rollbacks != 1 {
		t.Fatalf("commits=%d rollbacks=%d, want the update rolled back with the event", txr.commits, txr.rollbacks)
	}
}

func TestMarkRefundedBadIDAndUnconfigured(t *testing.T) {
	_, tenantStr := refundPgID(t)
	txr := &txRecorder{stub: &refundTxStub{}}
	if rec := markRefundedRequest(&OrdersHandler{runRefundTx: txr.run}, tenantStr, "not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id status = %d", rec.Code)
	}
	if txr.begins != 0 {
		t.Fatalf("tx began for an invalid id")
	}
	if rec := markRefundedRequest(&OrdersHandler{}, tenantStr, uuid.NewString()); rec.Code != http.StatusInternalServerError {
		t.Fatalf("unconfigured status = %d", rec.Code)
	}
}

func TestMarkRefundedAuditMetadata(t *testing.T) {
	_, tenantStr := refundPgID(t)
	payID, payStr := refundPgID(t)
	orderID, orderStr := refundPgID(t)
	stub := &refundTxStub{row: dbgen.AdminMarkPaymentRefundedRow{
		ID: payID, OrderID: orderID, Status: dbgen.PaymentStatusREFUNDED, Amount: pgtype.Int8{Int64: 99000, Valid: true},
	}}
	txr := &txRecorder{stub: stub}
	h := &OrdersHandler{runRefundTx: txr.run}

	var meta map[string]any
	router := chi.NewRouter()
	// Same shape as main.go: carrier outside, the audit middleware (here a
	// recorder calling the MetadataFunc after the handler) inside.
	router.With(RefundAuditCarrier, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			meta = MarkRefundedAuditMetadata(r, http.StatusOK)
		})
	}).Post("/p/{id}", h.MarkRefunded)
	req := httptest.NewRequest(http.MethodPost, "/p/"+payStr, nil)
	req = req.WithContext(tenant.WithTenant(req.Context(), tenantStr))
	router.ServeHTTP(httptest.NewRecorder(), req)

	if meta["tenantId"] != tenantStr || meta["orderId"] != orderStr || meta["amount"] != int64(99000) {
		t.Fatalf("metadata = %v", meta)
	}
}
