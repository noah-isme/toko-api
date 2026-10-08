package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	redis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/obs"
)

// webhookDB is the shared in-memory state behind the webhook stubs. It
// survives across deliveries so duplicate handling can be observed.
type webhookDB struct {
	order        dbgen.Order
	payment      dbgen.Payment
	reservations []dbgen.InventoryReservation

	calls []string // statement order inside the transaction
	// tenant passed to every tenant-filtered query
	tenants []pgtype.UUID

	orderUpdateErr error // UpdateOrderStatusIfAllowedForTenant failure override
	paymentGetErr  error
	beginErr       error
	commitErr      error

	flashCommits, flashReleases, stockReleases, paidTransitions int
	releasedVariants                                            []pgtype.UUID

	// voucher state behind the voucher.SettleQueries methods
	voucher            *dbgen.Voucher
	voucherUsages      []dbgen.InsertVoucherUsageParams
	voucherIncreaseErr error

	commits, rollbacks int
}

func (db *webhookDB) record(call string) { db.calls = append(db.calls, call) }

type stubWebhookStore struct{ db *webhookDB }

func (s stubWebhookStore) GetOrderByID(_ context.Context, id pgtype.UUID) (dbgen.Order, error) {
	if id != s.db.order.ID {
		return dbgen.Order{}, pgx.ErrNoRows
	}
	return s.db.order, nil
}

func (s stubWebhookStore) GetUserByID(context.Context, pgtype.UUID) (dbgen.GetUserByIDRow, error) {
	return dbgen.GetUserByIDRow{Email: "buyer@example.com"}, nil
}

func (s stubWebhookStore) Begin(context.Context) (webhookTx, error) {
	if s.db.beginErr != nil {
		return nil, s.db.beginErr
	}
	return stubWebhookTx(s), nil
}

type stubWebhookTx struct{ db *webhookDB }

func (t stubWebhookTx) Queries() webhookQueries { return stubWebhookQueries(t) }

func (t stubWebhookTx) Commit(context.Context) error {
	if t.db.commitErr != nil {
		return t.db.commitErr
	}
	t.db.commits++
	return nil
}

// Rollback counts only rollbacks of an uncommitted transaction (the handler
// defers Rollback, which is a no-op after Commit).
func (t stubWebhookTx) Rollback(context.Context) error {
	if t.db.commits == 0 {
		t.db.rollbacks++
	}
	return nil
}

type stubWebhookQueries struct{ db *webhookDB }

func (q stubWebhookQueries) ListInventoryReservationsByOrderForUpdate(_ context.Context, arg dbgen.ListInventoryReservationsByOrderForUpdateParams) ([]dbgen.InventoryReservation, error) {
	q.db.record("lock_reservations")
	q.db.tenants = append(q.db.tenants, arg.TenantID)
	return append([]dbgen.InventoryReservation(nil), q.db.reservations...), nil
}

func (q stubWebhookQueries) GetLatestPaymentByOrderForTenant(_ context.Context, arg dbgen.GetLatestPaymentByOrderForTenantParams) (dbgen.Payment, error) {
	q.db.record("lock_payment")
	q.db.tenants = append(q.db.tenants, arg.TenantID)
	if q.db.paymentGetErr != nil {
		return dbgen.Payment{}, q.db.paymentGetErr
	}
	return q.db.payment, nil
}

func (q stubWebhookQueries) UpdatePaymentStatus(_ context.Context, arg dbgen.UpdatePaymentStatusParams) error {
	q.db.record("update_payment")
	q.db.payment.Status = arg.Status
	return nil
}

func (q stubWebhookQueries) InsertPaymentEvent(context.Context, dbgen.InsertPaymentEventParams) error {
	return nil
}

func (q stubWebhookQueries) GetOrderByID(_ context.Context, id pgtype.UUID) (dbgen.Order, error) {
	return q.db.order, nil
}

func (q stubWebhookQueries) ListOrderItemsForStock(context.Context, pgtype.UUID) ([]dbgen.ListOrderItemsForStockRow, error) {
	return []dbgen.ListOrderItemsForStockRow{{Slug: "kaos"}}, nil
}

func (q stubWebhookQueries) TransitionInventoryReservation(_ context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error) {
	q.db.record("transition_reservation")
	for i := range q.db.reservations {
		r := &q.db.reservations[i]
		if r.ID == arg.ID {
			if r.Status != arg.FromStatus {
				return dbgen.InventoryReservation{}, pgx.ErrNoRows
			}
			r.Status = arg.ToStatus
			if arg.ToStatus == dbgen.InventoryReservationStatusCOMMITTED {
				q.db.paidTransitions++
			}
			return *r, nil
		}
	}
	return dbgen.InventoryReservation{}, pgx.ErrNoRows
}

func (q stubWebhookQueries) CommitFlashSaleReservations(context.Context, pgtype.UUID) error {
	q.db.flashCommits++
	return nil
}

func (q stubWebhookQueries) UpdateOrderStatusIfAllowedForTenant(_ context.Context, arg dbgen.UpdateOrderStatusIfAllowedForTenantParams) (pgtype.UUID, error) {
	q.db.record("update_order")
	q.db.tenants = append(q.db.tenants, arg.TenantID)
	if q.db.orderUpdateErr != nil {
		return pgtype.UUID{}, q.db.orderUpdateErr
	}
	if arg.TenantID != q.db.order.TenantID || q.db.order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		return pgtype.UUID{}, pgx.ErrNoRows
	}
	q.db.order.Status = arg.Status
	return q.db.order.ID, nil
}

func (q stubWebhookQueries) ReleaseVariantStock(_ context.Context, arg dbgen.ReleaseVariantStockParams) error {
	q.db.stockReleases++
	q.db.releasedVariants = append(q.db.releasedVariants, arg.ID)
	return nil
}

func (q stubWebhookQueries) ReleaseFlashSaleReservations(context.Context, pgtype.UUID) error {
	q.db.flashReleases++
	return nil
}

func (q stubWebhookQueries) UpdateOrderStatus(_ context.Context, arg dbgen.UpdateOrderStatusParams) error {
	q.db.record("update_order_unconditional")
	q.db.order.Status = arg.Status
	return nil
}

func (q stubWebhookQueries) GetVoucherByCodeForUpdate(_ context.Context, code string) (dbgen.Voucher, error) {
	q.db.record("lock_voucher")
	if q.db.voucher == nil || q.db.voucher.Code != code {
		return dbgen.Voucher{}, pgx.ErrNoRows
	}
	return *q.db.voucher, nil
}

func (q stubWebhookQueries) GetVoucherUsageByOrder(_ context.Context, arg dbgen.GetVoucherUsageByOrderParams) (dbgen.VoucherUsage, error) {
	for _, u := range q.db.voucherUsages {
		if u.VoucherID == arg.VoucherID && u.OrderID == arg.OrderID {
			return dbgen.VoucherUsage{ID: pgUUID(), VoucherID: u.VoucherID, OrderID: u.OrderID}, nil
		}
	}
	return dbgen.VoucherUsage{}, pgx.ErrNoRows
}

func (q stubWebhookQueries) InsertVoucherUsage(_ context.Context, arg dbgen.InsertVoucherUsageParams) error {
	q.db.voucherUsages = append(q.db.voucherUsages, arg)
	return nil
}

func (q stubWebhookQueries) IncreaseVoucherUsedCount(context.Context, pgtype.UUID) error {
	if q.db.voucherIncreaseErr != nil {
		return q.db.voucherIncreaseErr
	}
	q.db.voucher.UsedCount++
	return nil
}

// InSavepoint emulates SAVEPOINT / ROLLBACK TO SAVEPOINT on the in-memory state.
func (q stubWebhookQueries) InSavepoint(_ context.Context, fn func(q webhookQueries) error) error {
	snapshot := *q.db
	snapshot.reservations = append([]dbgen.InventoryReservation(nil), q.db.reservations...)
	if err := fn(q); err != nil {
		calls, tenants := q.db.calls, q.db.tenants
		*q.db = snapshot
		q.db.calls, q.db.tenants = calls, tenants
		return err
	}
	return nil
}

// eventRecorder is the event bus store; it records topics and can fail.
type eventRecorder struct {
	topics   []string
	payloads []map[string]any
	failOn   string
}

func (e *eventRecorder) InsertDomainEvent(_ context.Context, arg dbgen.InsertDomainEventParams) (dbgen.InsertDomainEventRow, error) {
	if e.failOn != "" && arg.Topic == e.failOn {
		return dbgen.InsertDomainEventRow{}, errors.New("event store down")
	}
	e.topics = append(e.topics, arg.Topic)
	var payload map[string]any
	_ = json.Unmarshal(arg.Payload, &payload)
	e.payloads = append(e.payloads, payload)
	return dbgen.InsertDomainEventRow{ID: pgUUID(), Topic: arg.Topic, AggregateID: arg.AggregateID, Payload: arg.Payload}, nil
}

func (e *eventRecorder) count(topic string) int {
	n := 0
	for _, t := range e.topics {
		if t == topic {
			n++
		}
	}
	return n
}

// fixedProvider accepts every webhook and reports the configured status
// (already normalised, as Midtrans.VerifyWebhook does).
type fixedProvider struct {
	orderID string
	status  string
	amount  int64
}

func (p fixedProvider) CreateIntent(context.Context, IntentRequest) (IntentResponse, error) {
	return IntentResponse{}, errors.New("not used")
}

func (p fixedProvider) VerifyWebhook(_ *http.Request, _ []byte) (WebhookVerifyResult, error) {
	return WebhookVerifyResult{Valid: true, OrderID: p.orderID, Amount: p.amount, Status: p.status}, nil
}

type webhookFixture struct {
	db     *webhookDB
	events *eventRecorder
	logs   *bytes.Buffer
	redis  *miniredis.Miniredis
	h      Webhook
}

// newWebhookFixture builds a PENDING_PAYMENT order of a random (non-default)
// tenant with one live reservation and a PENDING payment.
func newWebhookFixture(t *testing.T, status string) *webhookFixture {
	t.Helper()
	tenantID, orderID := pgUUID(), pgUUID()
	db := &webhookDB{
		order:   dbgen.Order{ID: orderID, TenantID: tenantID, Status: dbgen.OrderStatusPENDINGPAYMENT, UserID: pgUUID()},
		payment: dbgen.Payment{ID: pgUUID(), OrderID: orderID, TenantID: tenantID, Status: dbgen.PaymentStatusPENDING, Amount: pgtype.Int8{Int64: 150000, Valid: true}},
	}
	live := reservation(dbgen.InventoryReservationStatusRESERVED, time.Now().Add(10*time.Minute))
	live.OrderID, live.TenantID = orderID, tenantID
	db.reservations = []dbgen.InventoryReservation{live}

	mr := miniredis.RunT(t)
	rec := &eventRecorder{}
	logs := &bytes.Buffer{}
	logger := zerolog.New(logs)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return &webhookFixture{
		db:     db,
		events: rec,
		logs:   logs,
		redis:  mr,
		h: Webhook{
			Providers: map[string]Provider{"midtrans": fixedProvider{orderID: cart.UUIDString(orderID), status: status, amount: 150000}},
			Replay:    client,
			ReplayTTL: time.Hour,
			Events:    &events.Bus{Store: rec},
			Logger:    &logger,
			store:     stubWebhookStore{db: db},
		},
	}
}

// deliver posts body to the webhook without any tenant header.
func (f *webhookFixture) deliver(t *testing.T, h Webhook, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	router.Post("/api/v1/webhooks/{provider}", h.Handle)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/midtrans", strings.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func replayKey(body string) string { return "wh:midtrans:" + common.Sha256Hex(body) }

func assertLockOrder(t *testing.T, calls []string) {
	t.Helper()
	if len(calls) < 2 || calls[0] != "lock_reservations" || calls[1] != "lock_payment" {
		t.Fatalf("lock order = %v, want lock_reservations then lock_payment first", calls)
	}
	for i, c := range calls {
		if strings.HasPrefix(c, "update_order") {
			for _, later := range calls[i+1:] {
				if later == "lock_reservations" || later == "lock_payment" {
					t.Fatalf("lock taken after the order row: %v", calls)
				}
			}
		}
	}
}

func TestWebhookPaidSettlesPendingOrder(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	body := `{"n":1}`
	rec := f.deliver(t, f.h, body)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.db.reservations[0].Status != dbgen.InventoryReservationStatusCOMMITTED {
		t.Fatalf("reservation = %s, want COMMITTED", f.db.reservations[0].Status)
	}
	if f.db.order.Status != dbgen.OrderStatusPAID || f.db.payment.Status != dbgen.PaymentStatusPAID {
		t.Fatalf("order=%s payment=%s, want PAID/PAID", f.db.order.Status, f.db.payment.Status)
	}
	if f.db.flashCommits != 1 {
		t.Fatalf("flash-sale commits = %d, want 1", f.db.flashCommits)
	}
	if f.events.count(events.TopicOrderPaid) != 1 || f.events.count(events.TopicPaymentRefundNeeded) != 0 {
		t.Fatalf("events = %v, want one order.paid", f.events.topics)
	}
	assertLockOrder(t, f.db.calls)
	// Reservations are committed before the order moves to PAID.
	if strings.Join(f.db.calls, ",") != "lock_reservations,lock_payment,update_payment,transition_reservation,update_order" {
		t.Fatalf("statement order = %v", f.db.calls)
	}
	if !f.redis.Exists(replayKey(body)) {
		t.Fatal("replay key must be kept after a 204")
	}
}

// Midtrans sends no tenant header: the tenant comes from the order row, so an
// order of a non-default tenant settles and every query is scoped to it.
func TestWebhookPaidNonDefaultTenantWithoutHeader(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	rec := f.deliver(t, f.h, `{"tenant":"other"}`)
	if rec.Code != http.StatusNoContent || f.db.order.Status != dbgen.OrderStatusPAID {
		t.Fatalf("status=%d order=%s, want 204 and PAID", rec.Code, f.db.order.Status)
	}
	if len(f.db.tenants) == 0 {
		t.Fatal("no tenant-filtered query ran")
	}
	for _, tenantID := range f.db.tenants {
		if tenantID != f.db.order.TenantID {
			t.Fatalf("query scoped to %s, want order tenant %s", cart.UUIDString(tenantID), cart.UUIDString(f.db.order.TenantID))
		}
	}
}

func TestWebhookPaidOnCancelledOrderNeedsRefund(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	f.db.order.Status = dbgen.OrderStatusCANCELLED
	f.db.reservations[0].Status = dbgen.InventoryReservationStatusRELEASED
	obs.MustRegisterDomainMetrics("toko", prometheus.NewRegistry())
	refundCounter := obs.PaymentRefundNeededTotal.WithLabelValues("midtrans", refundReasonOrderNotPayable)
	before := testutil.ToFloat64(refundCounter)
	rec := f.deliver(t, f.h, `{"n":2}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := testutil.ToFloat64(refundCounter) - before; got != 1 {
		t.Fatalf("refund_needed counter delta = %v, want 1", got)
	}
	// A duplicate PAID delivery (different body, so not a replay) sees the
	// payment already PAID: no second refund flag, counter unchanged.
	if dup := f.deliver(t, f.h, `{"n":"2-dup"}`); dup.Code != http.StatusNoContent {
		t.Fatalf("duplicate status = %d body=%s", dup.Code, dup.Body.String())
	}
	if got := testutil.ToFloat64(refundCounter) - before; got != 1 {
		t.Fatalf("refund_needed counter delta after duplicate = %v, want 1", got)
	}
	if f.db.payment.Status != dbgen.PaymentStatusPAID {
		t.Fatalf("payment = %s, want PAID (the money arrived)", f.db.payment.Status)
	}
	if f.db.order.Status != dbgen.OrderStatusCANCELLED {
		t.Fatalf("order = %s, want CANCELLED (not resurrected)", f.db.order.Status)
	}
	if f.db.paidTransitions != 0 || f.db.flashCommits != 0 {
		t.Fatalf("commits=%d flash=%d, want none", f.db.paidTransitions, f.db.flashCommits)
	}
	for _, c := range f.db.calls {
		if strings.HasPrefix(c, "update_order") {
			t.Fatalf("order must not be touched: %v", f.db.calls)
		}
	}
	if f.events.count(events.TopicOrderPaid) != 0 || f.events.count(events.TopicPaymentRefundNeeded) != 1 {
		t.Fatalf("events = %v, want only payment.refund_needed", f.events.topics)
	}
	payload := f.events.payloads[len(f.events.payloads)-1]
	for _, key := range []string{"orderId", "paymentId", "amount", "orderStatus", "reason"} {
		if _, ok := payload[key]; !ok {
			t.Fatalf("refund_needed payload misses %q: %v", key, payload)
		}
	}
	if payload["orderStatus"] != "CANCELLED" || payload["reason"] != refundReasonOrderNotPayable || payload["amount"] != float64(150000) {
		t.Fatalf("refund_needed payload = %v", payload)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, `"level":"warn"`) || !strings.Contains(logs, refundNeededLogMessage) ||
		!strings.Contains(logs, cart.UUIDString(f.db.order.ID)) || !strings.Contains(logs, cart.UUIDString(f.db.payment.ID)) {
		t.Fatalf("missing refund warning with ids: %s", logs)
	}
	assertLockOrder(t, f.db.calls)
}

func TestWebhookPaidWithoutCommittableReservationNeedsRefund(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	f.db.reservations[0].Status = dbgen.InventoryReservationStatusEXPIRED
	rec := f.deliver(t, f.h, `{"n":3}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.db.order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		t.Fatalf("order = %s, want PENDING_PAYMENT (not moved to PAID)", f.db.order.Status)
	}
	if f.db.payment.Status != dbgen.PaymentStatusPAID || f.db.flashCommits != 0 {
		t.Fatalf("payment=%s flash=%d, want PAID and no flash-sale commit", f.db.payment.Status, f.db.flashCommits)
	}
	if f.events.count(events.TopicOrderPaid) != 0 || f.events.count(events.TopicPaymentRefundNeeded) != 1 {
		t.Fatalf("events = %v, want only payment.refund_needed", f.events.topics)
	}
	if f.events.payloads[0]["reason"] != refundReasonNoReservation {
		t.Fatalf("reason = %v", f.events.payloads[0]["reason"])
	}
}

// The order moved away from PENDING_PAYMENT after the unlocked read (e.g. an
// admin cancel): the conditional transition refuses, the reservation commits
// are rolled back with the savepoint, and the payment is flagged for refund.
func TestWebhookPaidOrderTransitionRefusedRollsBackCommits(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	f.db.orderUpdateErr = pgx.ErrNoRows
	rec := f.deliver(t, f.h, `{"n":4}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.db.reservations[0].Status != dbgen.InventoryReservationStatusRESERVED || f.db.flashCommits != 0 {
		t.Fatalf("reservation=%s flash=%d, want commits rolled back", f.db.reservations[0].Status, f.db.flashCommits)
	}
	if f.db.payment.Status != dbgen.PaymentStatusPAID {
		t.Fatalf("payment = %s, want PAID", f.db.payment.Status)
	}
	if f.events.count(events.TopicPaymentRefundNeeded) != 1 || f.events.count(events.TopicOrderPaid) != 0 {
		t.Fatalf("events = %v", f.events.topics)
	}
}

func TestWebhookDuplicatePaidSettlesOnce(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	body := `{"n":5}`
	if rec := f.deliver(t, f.h, body); rec.Code != http.StatusNoContent {
		t.Fatalf("first delivery status = %d", rec.Code)
	}
	// A genuine duplicate is short-circuited by the replay store.
	if rec := f.deliver(t, f.h, body); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate with replay store = %d, want 409", rec.Code)
	}
	// With the replay store disabled the duplicate reaches the transaction.
	noReplay := f.h
	noReplay.Replay = nil
	if rec := f.deliver(t, noReplay, body); rec.Code != http.StatusNoContent {
		t.Fatalf("second delivery status = %d body=%s", rec.Code, rec.Body.String())
	}
	if n := f.events.count(events.TopicOrderPaid); n != 1 {
		t.Fatalf("order.paid emitted %d times, want 1", n)
	}
	if n := f.events.count(events.TopicPaymentRefundNeeded); n != 0 {
		t.Fatalf("payment.refund_needed emitted %d times, want 0", n)
	}
	if f.db.paidTransitions != 1 || f.db.flashCommits != 1 {
		t.Fatalf("commits=%d flash=%d, want 1/1", f.db.paidTransitions, f.db.flashCommits)
	}
}

// withStatus returns a copy of h whose provider reports status for this order.
func (f *webhookFixture) withStatus(status string) Webhook {
	h := f.h
	h.Providers = map[string]Provider{"midtrans": fixedProvider{orderID: cart.UUIDString(f.db.order.ID), status: status, amount: 150000}}
	return h
}

// A pending notification that arrives after the payment is PAID must not
// downgrade it, touch stock or the order, and still acknowledges with 204.
func TestWebhookPendingAfterPaidKeepsPaymentPaid(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	if rec := f.deliver(t, f.h, `{"n":"paid"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("paid delivery status = %d", rec.Code)
	}
	updatesBefore := strings.Count(strings.Join(f.db.calls, ","), "update_payment")
	f.db.calls = nil

	pendingBody := `{"n":"pending"}`
	rec := f.deliver(t, f.withStatus("pending"), pendingBody)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("pending delivery status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.db.payment.Status != dbgen.PaymentStatusPAID || f.db.order.Status != dbgen.OrderStatusPAID {
		t.Fatalf("payment=%s order=%s, want PAID/PAID", f.db.payment.Status, f.db.order.Status)
	}
	if updatesBefore != 1 || strings.Contains(strings.Join(f.db.calls, ","), "update_") || strings.Contains(strings.Join(f.db.calls, ","), "transition_") {
		t.Fatalf("ignored delivery wrote to the database: %v", f.db.calls)
	}
	if f.db.stockReleases != 0 || f.db.flashReleases != 0 || f.db.reservations[0].Status != dbgen.InventoryReservationStatusCOMMITTED {
		t.Fatalf("stock touched: stock=%d flash=%d reservation=%s", f.db.stockReleases, f.db.flashReleases, f.db.reservations[0].Status)
	}
	if f.events.count(events.TopicOrderPaid) != 1 || f.events.count(events.TopicPaymentRefundNeeded) != 0 || len(f.events.topics) != 1 {
		t.Fatalf("events = %v, want only the first order.paid", f.events.topics)
	}
	if !strings.Contains(f.logs.String(), downgradeIgnoredLogMessage) {
		t.Fatalf("ignored delivery not logged: %s", f.logs.String())
	}
	if !f.redis.Exists(replayKey(pendingBody)) {
		t.Fatal("replay key must be kept after the ignored 204")
	}
}

// PAID, pending, PAID again: the order settles exactly once and the later PAID
// delivery is a plain duplicate, never a false refund flag.
func TestWebhookPaidPendingPaidSettlesOnceWithoutRefund(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	for i, status := range []string{"PAID", "pending", "PAID"} {
		rec := f.deliver(t, f.withStatus(status), `{"n":"seq`+string(rune('0'+i))+`"}`)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delivery %d (%s) status = %d body=%s", i, status, rec.Code, rec.Body.String())
		}
	}
	if n := f.events.count(events.TopicOrderPaid); n != 1 {
		t.Fatalf("order.paid emitted %d times, want exactly 1 (events %v)", n, f.events.topics)
	}
	if n := f.events.count(events.TopicPaymentRefundNeeded); n != 0 {
		t.Fatalf("payment.refund_needed emitted %d times, want 0", n)
	}
	if f.db.payment.Status != dbgen.PaymentStatusPAID || f.db.order.Status != dbgen.OrderStatusPAID {
		t.Fatalf("payment=%s order=%s, want PAID/PAID", f.db.payment.Status, f.db.order.Status)
	}
	if f.db.paidTransitions != 1 || f.db.flashCommits != 1 {
		t.Fatalf("commits=%d flash=%d, want 1/1", f.db.paidTransitions, f.db.flashCommits)
	}
}

// A second, distinct payment that settles against an order already in the paid
// lineage is a genuine double payment and must still be flagged for refund,
// just like a payment against a CANCELLED order.
func TestEmitRefundNeededFlagsSecondPaymentOnPaidOrder(t *testing.T) {
	for _, status := range []dbgen.OrderStatus{
		dbgen.OrderStatusCANCELLED, dbgen.OrderStatusPAID, dbgen.OrderStatusPACKED,
		dbgen.OrderStatusSHIPPED, dbgen.OrderStatusOUTFORDELIVERY, dbgen.OrderStatusDELIVERED,
	} {
		t.Run(string(status), func(t *testing.T) {
			f := newWebhookFixture(t, "PAID")
			f.h.emitRefundNeeded(context.Background(), webhookOutcome{
				order:        dbgen.Order{ID: pgUUID(), Status: status},
				payment:      dbgen.Payment{ID: pgUUID()},
				refundReason: refundReasonOrderNotPayable,
			})
			if f.events.count(events.TopicPaymentRefundNeeded) != 1 {
				t.Fatalf("events = %v, want one refund_needed for a %s order", f.events.topics, status)
			}
		})
	}
}

func TestWebhookReplayKeyReleasedOnFailure(t *testing.T) {
	cases := []struct {
		name     string
		break_   func(db *webhookDB)
		wantCode int
	}{
		{"commit fails", func(db *webhookDB) { db.commitErr = errors.New("commit failed") }, http.StatusInternalServerError},
		{"begin fails", func(db *webhookDB) { db.beginErr = errors.New("pool exhausted") }, http.StatusInternalServerError},
		{"payment lookup fails", func(db *webhookDB) { db.paymentGetErr = errors.New("connection reset") }, http.StatusInternalServerError},
		{"order transition fails", func(db *webhookDB) { db.orderUpdateErr = errors.New("deadlock detected") }, http.StatusInternalServerError},
		{"payment not found", func(db *webhookDB) { db.paymentGetErr = pgx.ErrNoRows }, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebhookFixture(t, "PAID")
			body := `{"n":"` + tc.name + `"}`
			tc.break_(f.db)
			rec := f.deliver(t, f.h, body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if f.redis.Exists(replayKey(body)) {
				t.Fatal("replay key must be deleted after a failed delivery")
			}
			if f.events.count(events.TopicOrderPaid) != 0 {
				t.Fatalf("no event may be emitted for a failed delivery: %v", f.events.topics)
			}
		})
	}

	t.Run("provider retry after failure is processed", func(t *testing.T) {
		f := newWebhookFixture(t, "PAID")
		body := `{"n":"retry"}`
		f.db.commitErr = errors.New("commit failed")
		if rec := f.deliver(t, f.h, body); rec.Code != http.StatusInternalServerError {
			t.Fatalf("first status = %d", rec.Code)
		}
		f.db.commitErr = nil
		f.db.order.Status, f.db.payment.Status = dbgen.OrderStatusPENDINGPAYMENT, dbgen.PaymentStatusPENDING
		f.db.reservations[0].Status = dbgen.InventoryReservationStatusRESERVED
		if rec := f.deliver(t, f.h, body); rec.Code != http.StatusNoContent {
			t.Fatalf("retry status = %d, want 204 (not 409 REPLAY)", rec.Code)
		}
		if !f.redis.Exists(replayKey(body)) {
			t.Fatal("replay key must be kept after the successful retry")
		}
	})
}

func TestWebhookRefundNeededEmitFailureLogsError(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	f.db.order.Status = dbgen.OrderStatusCANCELLED
	f.events.failOn = events.TopicPaymentRefundNeeded
	rec := f.deliver(t, f.h, `{"n":6}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry["level"] == "error" && entry["orderId"] == cart.UUIDString(f.db.order.ID) && entry["paymentId"] == cart.UUIDString(f.db.payment.ID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected an error log with orderId and paymentId, got: %s", f.logs.String())
	}
}

func TestWebhookFailedReleasesUnderGlobalLockOrder(t *testing.T) {
	f := newWebhookFixture(t, "EXPIRED")
	rec := f.deliver(t, f.h, `{"n":7}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	assertLockOrder(t, f.db.calls)
	if f.db.reservations[0].Status != dbgen.InventoryReservationStatusRELEASED || f.db.stockReleases != 1 || f.db.flashReleases != 1 {
		t.Fatalf("reservation=%s stock=%d flash=%d", f.db.reservations[0].Status, f.db.stockReleases, f.db.flashReleases)
	}
	if f.db.order.Status != dbgen.OrderStatusCANCELLED {
		t.Fatalf("order = %s, want CANCELLED", f.db.order.Status)
	}
	if f.events.count(events.TopicPaymentExpired) != 1 || f.events.count(events.TopicOrderCanceled) != 1 {
		t.Fatalf("events = %v", f.events.topics)
	}
}

func TestWebhookUnknownOrderIsNotFound(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	f.h.Providers = map[string]Provider{"midtrans": fixedProvider{orderID: cart.UUIDString(pgUUID()), status: "PAID"}}
	body := `{"n":8}`
	rec := f.deliver(t, f.h, body)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if len(f.db.calls) != 0 {
		t.Fatalf("no transaction work expected: %v", f.db.calls)
	}
	if f.redis.Exists(replayKey(body)) {
		t.Fatal("replay key must be deleted after a 404")
	}
}

type statusStubQueries struct {
	payment    dbgen.Payment
	paymentErr error
	order      dbgen.Order
}

func (q statusStubQueries) GetLatestPaymentByOrder(context.Context, pgtype.UUID) (dbgen.Payment, error) {
	return q.payment, q.paymentErr
}

func (q statusStubQueries) GetOrderByID(context.Context, pgtype.UUID) (dbgen.Order, error) {
	return q.order, nil
}

func TestConsolidatedStatusRefundPending(t *testing.T) {
	cases := []struct {
		name    string
		payment dbgen.PaymentStatus
		order   dbgen.OrderStatus
		want    string
	}{
		{"paid payment on cancelled order", dbgen.PaymentStatusPAID, dbgen.OrderStatusCANCELLED, StatusRefundPending},
		{"paid payment on pending order", dbgen.PaymentStatusPAID, dbgen.OrderStatusPENDINGPAYMENT, StatusRefundPending},
		{"paid payment on paid order", dbgen.PaymentStatusPAID, dbgen.OrderStatusPAID, "PAID"},
		{"paid payment on shipped order", dbgen.PaymentStatusPAID, dbgen.OrderStatusSHIPPED, "PAID"},
		{"paid payment on delivered order", dbgen.PaymentStatusPAID, dbgen.OrderStatusDELIVERED, "PAID"},
		{"pending payment", dbgen.PaymentStatusPENDING, dbgen.OrderStatusPENDINGPAYMENT, "PENDING"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := statusStubQueries{payment: dbgen.Payment{Status: tc.payment}, order: dbgen.Order{Status: tc.order}}
			got, err := consolidatedStatus(context.Background(), q, pgUUID())
			if err != nil || got != tc.want {
				t.Fatalf("status = %q err=%v, want %q", got, err, tc.want)
			}
		})
	}
}

// The obs package pre-initialises the refund-needed series from its own copy
// of the reason strings; they must match the reasons the webhook emits.
func TestRefundNeededReasonsMatchObs(t *testing.T) {
	want := map[string]bool{refundReasonOrderNotPayable: false, refundReasonNoReservation: false}
	for _, r := range obs.RefundNeededReasons {
		if _, ok := want[r]; !ok {
			t.Fatalf("obs reason %q is not emitted by the webhook", r)
		}
		want[r] = true
	}
	for r, seen := range want {
		if !seen {
			t.Fatalf("webhook reason %q missing from obs.RefundNeededReasons", r)
		}
	}
}

// REFUNDED is terminal: once admin mark-refunded wrote it, a re-sent
// settlement or pending delivery is acknowledged and writes nothing, and a
// provider refund notification never writes REFUNDED (or anything else) on a
// PAID payment.
func TestWebhookRefundedIsTerminal(t *testing.T) {
	cases := []struct {
		name          string
		paymentStatus dbgen.PaymentStatus
		orderStatus   dbgen.OrderStatus
		incoming      string
		wantLog       string
	}{
		{"refunded + settlement (normalised PAID)", dbgen.PaymentStatusREFUNDED, dbgen.OrderStatusCANCELLED, "PAID", refundedTerminalLogMessage},
		{"refunded + pending", dbgen.PaymentStatusREFUNDED, dbgen.OrderStatusCANCELLED, "pending", refundedTerminalLogMessage},
		{"paid + provider refund", dbgen.PaymentStatusPAID, dbgen.OrderStatusPAID, "refund", providerRefundIgnoredLogMsg},
		{"paid + provider REFUNDED", dbgen.PaymentStatusPAID, dbgen.OrderStatusPAID, "REFUNDED", providerRefundIgnoredLogMsg},
	}
	obs.MustRegisterDomainMetrics("toko", prometheus.NewRegistry())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebhookFixture(t, tc.incoming)
			f.db.payment.Status = tc.paymentStatus
			f.db.order.Status = tc.orderStatus
			counter := obs.PaymentRefundNeededTotal.WithLabelValues("midtrans", refundReasonOrderNotPayable)
			before := testutil.ToFloat64(counter)

			rec := f.deliver(t, f.h, `{"n":"`+tc.name+`"}`)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if f.db.payment.Status != tc.paymentStatus || f.db.order.Status != tc.orderStatus {
				t.Fatalf("payment=%s order=%s, want %s/%s (untouched)", f.db.payment.Status, f.db.order.Status, tc.paymentStatus, tc.orderStatus)
			}
			if got := strings.Join(f.db.calls, ","); got != "lock_reservations,lock_payment" {
				t.Fatalf("calls = %s, want only the two locked reads", got)
			}
			if f.db.paidTransitions != 0 || f.db.stockReleases != 0 || f.db.flashCommits != 0 || f.db.flashReleases != 0 || len(f.db.voucherUsages) != 0 {
				t.Fatalf("side effects: transitions=%d stock=%d flash=%d/%d vouchers=%d",
					f.db.paidTransitions, f.db.stockReleases, f.db.flashCommits, f.db.flashReleases, len(f.db.voucherUsages))
			}
			if len(f.events.topics) != 0 {
				t.Fatalf("events = %v, want none", f.events.topics)
			}
			if got := testutil.ToFloat64(counter) - before; got != 0 {
				t.Fatalf("refund_needed counter delta = %v, want 0", got)
			}
			if logs := f.logs.String(); !strings.Contains(logs, tc.wantLog) {
				t.Fatalf("missing log %q: %s", tc.wantLog, logs)
			}
		})
	}
}

func TestNormaliseWebhookStatusRefunded(t *testing.T) {
	for _, in := range []string{"REFUNDED", "refunded", "refund", " Refund "} {
		if got := normaliseWebhookStatus(in); got != dbgen.PaymentStatusREFUNDED {
			t.Fatalf("normaliseWebhookStatus(%q) = %s, want REFUNDED", in, got)
		}
	}
}

// The FAILED/EXPIRED release path returns stock in variant_id order even when
// the reservations were locked (by id) in the opposite variant order.
func TestWebhookExpiredReleasesInVariantOrder(t *testing.T) {
	f := newWebhookFixture(t, "EXPIRED")
	low, high := variantUUID(0x01), variantUUID(0xf0)
	f.db.reservations[0].VariantID = high
	second := reservation(dbgen.InventoryReservationStatusRESERVED, time.Now().Add(10*time.Minute))
	second.OrderID, second.TenantID, second.VariantID = f.db.order.ID, f.db.order.TenantID, low
	f.db.reservations = append(f.db.reservations, second)
	if rec := f.deliver(t, f.h, `{"n":"variant-order"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(f.db.releasedVariants) != 2 || f.db.releasedVariants[0] != low || f.db.releasedVariants[1] != high {
		t.Fatalf("released variants = %v, want [low high]", f.db.releasedVariants)
	}
}

// The webhook's order.canceled payload keeps its shape: orderId, paymentId,
// status (the payment status), userId, email; no reason or source.
func TestWebhookOrderCanceledPayload(t *testing.T) {
	f := newWebhookFixture(t, "EXPIRED")
	if rec := f.deliver(t, f.h, `{"n":"canceled-payload"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	for i, topic := range f.events.topics {
		if topic != events.TopicOrderCanceled {
			continue
		}
		want := map[string]any{
			"orderId":   cart.UUIDString(f.db.order.ID),
			"paymentId": cart.UUIDString(f.db.payment.ID),
			"status":    "EXPIRED",
			"userId":    cart.UUIDString(f.db.order.UserID),
			"email":     "buyer@example.com",
		}
		if !reflect.DeepEqual(f.events.payloads[i], want) {
			t.Fatalf("payload = %v, want %v", f.events.payloads[i], want)
		}
		return
	}
	t.Fatalf("no order.canceled event: %v", f.events.topics)
}
