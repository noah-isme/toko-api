package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
)

// sweepStub records writes per order. InSavepoint stages writes made inside fn
// and discards them when fn fails, mimicking ROLLBACK TO SAVEPOINT.
type sweepStub struct {
	expired      []dbgen.InventoryReservation
	payments     map[[16]byte]dbgen.Payment
	paymentErr   map[[16]byte]error
	orderStatus  map[[16]byte]dbgen.OrderStatus
	releaseErr   map[[16]byte]error
	listErr      error
	reservations map[[16]byte]dbgen.InventoryReservationStatus

	staged     []func()
	inSP       bool
	committed  []string
	rolledBack int
	batchCalls int
}

func (s *sweepStub) write(fn func()) {
	if s.inSP {
		s.staged = append(s.staged, fn)
		return
	}
	fn()
}

func (s *sweepStub) ListExpiredInventoryReservationsForTenant(context.Context, pgtype.UUID) ([]dbgen.InventoryReservation, error) {
	return s.expired, s.listErr
}

// ListExpiredInventoryReservationsForTenantBatch pages s.expired (sorted by
// id) like the SQL: rows with id > AfterID that are still RESERVED.
func (s *sweepStub) ListExpiredInventoryReservationsForTenantBatch(_ context.Context, arg dbgen.ListExpiredInventoryReservationsForTenantBatchParams) ([]dbgen.InventoryReservation, error) {
	s.batchCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	sorted := append([]dbgen.InventoryReservation(nil), s.expired...)
	sort.Slice(sorted, func(i, j int) bool { return bytes.Compare(sorted[i].ID.Bytes[:], sorted[j].ID.Bytes[:]) < 0 })
	var out []dbgen.InventoryReservation
	for _, r := range sorted {
		if bytes.Compare(r.ID.Bytes[:], arg.AfterID.Bytes[:]) <= 0 || s.reservations[r.ID.Bytes] != dbgen.InventoryReservationStatusRESERVED {
			continue
		}
		if len(out) == int(arg.LimitValue) {
			break
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *sweepStub) TransitionInventoryReservation(_ context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error) {
	if s.reservations[arg.ID.Bytes] != arg.FromStatus {
		return dbgen.InventoryReservation{}, pgx.ErrNoRows
	}
	s.write(func() { s.reservations[arg.ID.Bytes] = arg.ToStatus })
	return dbgen.InventoryReservation{ID: arg.ID, Status: arg.ToStatus}, nil
}

func (s *sweepStub) ReleaseVariantStock(_ context.Context, arg dbgen.ReleaseVariantStockParams) error {
	s.write(func() { s.committed = append(s.committed, "stock:"+uuid.UUID(arg.ID.Bytes).String()) })
	return nil
}

func (s *sweepStub) ReleaseFlashSaleReservations(_ context.Context, orderID pgtype.UUID) error {
	if err := s.releaseErr[orderID.Bytes]; err != nil {
		return err
	}
	s.write(func() { s.committed = append(s.committed, "flash:"+uuid.UUID(orderID.Bytes).String()) })
	return nil
}

func (s *sweepStub) GetLatestPaymentByOrderForTenant(_ context.Context, arg dbgen.GetLatestPaymentByOrderForTenantParams) (dbgen.Payment, error) {
	if err := s.paymentErr[arg.OrderID.Bytes]; err != nil {
		return dbgen.Payment{}, err
	}
	p, ok := s.payments[arg.OrderID.Bytes]
	if !ok {
		return dbgen.Payment{}, pgx.ErrNoRows
	}
	return p, nil
}

func (s *sweepStub) ExpirePendingPaymentsByOrder(_ context.Context, arg dbgen.ExpirePendingPaymentsByOrderParams) error {
	p, ok := s.payments[arg.OrderID.Bytes]
	if ok && p.Status == dbgen.PaymentStatusPENDING {
		s.write(func() {
			p.Status = dbgen.PaymentStatusEXPIRED
			s.payments[arg.OrderID.Bytes] = p
		})
	}
	return nil
}

func (s *sweepStub) CancelPendingOrderForTenant(_ context.Context, arg dbgen.CancelPendingOrderForTenantParams) (pgtype.UUID, error) {
	if s.orderStatus[arg.ID.Bytes] != dbgen.OrderStatusPENDINGPAYMENT {
		return pgtype.UUID{}, pgx.ErrNoRows
	}
	s.write(func() { s.orderStatus[arg.ID.Bytes] = dbgen.OrderStatusCANCELLED })
	return arg.ID, nil
}

func (s *sweepStub) InSavepoint(_ context.Context, fn func(q sweepQueries) error) error {
	s.inSP, s.staged = true, nil
	err := fn(s)
	s.inSP = false
	if err != nil {
		s.staged = nil
		s.rolledBack++
		return err
	}
	for _, w := range s.staged {
		w()
	}
	s.staged = nil
	return nil
}

func newSweepStub() *sweepStub {
	return &sweepStub{
		payments:     map[[16]byte]dbgen.Payment{},
		paymentErr:   map[[16]byte]error{},
		orderStatus:  map[[16]byte]dbgen.OrderStatus{},
		releaseErr:   map[[16]byte]error{},
		reservations: map[[16]byte]dbgen.InventoryReservationStatus{},
	}
}

func newPgUUID() pgtype.UUID { return pgtype.UUID{Bytes: uuid.New(), Valid: true} }

// addOrder registers an order holding one expired RESERVED row.
func (s *sweepStub) addOrder(status dbgen.OrderStatus) pgtype.UUID {
	orderID := newPgUUID()
	r := dbgen.InventoryReservation{ID: newPgUUID(), OrderID: orderID, VariantID: newPgUUID(), Qty: 1, Status: dbgen.InventoryReservationStatusRESERVED}
	s.expired = append(s.expired, r)
	s.reservations[r.ID.Bytes] = r.Status
	s.orderStatus[orderID.Bytes] = status
	return orderID
}

func (s *sweepStub) released(orderID pgtype.UUID) bool {
	for _, c := range s.committed {
		if c == "flash:"+uuid.UUID(orderID.Bytes).String() {
			return true
		}
	}
	return false
}

func TestCancelOrdersWithExpiredStock(t *testing.T) {
	tenantID := newPgUUID()
	boom := errors.New("connection reset")

	t.Run("pending order without payment is cancelled", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{o})
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusCANCELLED {
			t.Fatalf("order status %s, want CANCELLED", s.orderStatus[o.Bytes])
		}
	})

	t.Run("pending order with pending payment is cancelled and payment expired", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.payments[o.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPENDING}
		cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{o})
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusCANCELLED || s.payments[o.Bytes].Status != dbgen.PaymentStatusEXPIRED {
			t.Fatalf("got order %s payment %s", s.orderStatus[o.Bytes], s.payments[o.Bytes].Status)
		}
	})

	t.Run("paid payment leaves order untouched", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.payments[o.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPAID}
		cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{o})
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusPENDINGPAYMENT || s.payments[o.Bytes].Status != dbgen.PaymentStatusPAID {
			t.Fatalf("got order %s payment %s", s.orderStatus[o.Bytes], s.payments[o.Bytes].Status)
		}
	})

	t.Run("PAID order is never cancelled, even without a PAID payment row", func(t *testing.T) {
		s := newSweepStub()
		withoutPayment := s.addOrder(dbgen.OrderStatusPAID)
		withPending := s.addOrder(dbgen.OrderStatusPAID)
		s.payments[withPending.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPENDING}
		cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{withoutPayment, withPending})
		for _, o := range []pgtype.UUID{withoutPayment, withPending} {
			if s.orderStatus[o.Bytes] != dbgen.OrderStatusPAID {
				t.Fatalf("order status %s, want PAID", s.orderStatus[o.Bytes])
			}
		}
		if s.rolledBack != 0 {
			t.Fatalf("rolledBack %d, want 0 (ErrNoRows is a skip, not a failure)", s.rolledBack)
		}
	})

	t.Run("cancelled order holding reserved rows gets stock back, cancel skipped", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusCANCELLED)
		if _, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, pgtype.UUID{}, 0); err != nil {
			t.Fatal(err)
		}
		if !s.released(o) || s.reservations[s.expired[0].ID.Bytes] != dbgen.InventoryReservationStatusEXPIRED {
			t.Fatalf("stock not released for cancelled order: %v", s.committed)
		}
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusCANCELLED || s.rolledBack != 0 {
			t.Fatalf("order %s rolledBack %d", s.orderStatus[o.Bytes], s.rolledBack)
		}
	})

	t.Run("payment lookup error is rolled back, logged and skipped", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.paymentErr[o.Bytes] = boom
		var buf bytes.Buffer
		logger := zerolog.New(&buf)
		if got := cancelOrdersWithExpiredStock(context.Background(), s, &logger, tenantID, []pgtype.UUID{o}); len(got) != 0 {
			t.Fatalf("cancelled = %v, want none", got)
		}
		if s.rolledBack != 1 || s.orderStatus[o.Bytes] != dbgen.OrderStatusPENDINGPAYMENT {
			t.Fatalf("rolledBack %d order %s", s.rolledBack, s.orderStatus[o.Bytes])
		}
		if !strings.Contains(buf.String(), "connection reset") || !strings.Contains(buf.String(), uuid.UUID(o.Bytes).String()) {
			t.Fatalf("warning not logged: %s", buf.String())
		}
	})

	t.Run("first order fails, second is still processed", func(t *testing.T) {
		s := newSweepStub()
		a := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		b := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.paymentErr[a.Bytes] = boom
		cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{a, b})
		if s.orderStatus[a.Bytes] != dbgen.OrderStatusPENDINGPAYMENT || s.orderStatus[b.Bytes] != dbgen.OrderStatusCANCELLED {
			t.Fatalf("got a=%s b=%s", s.orderStatus[a.Bytes], s.orderStatus[b.Bytes])
		}
	})
}

func TestSweepExpiredReservations(t *testing.T) {
	tenantID := newPgUUID()

	t.Run("listing error aborts", func(t *testing.T) {
		s := newSweepStub()
		s.listErr = errors.New("db down")
		if _, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, pgtype.UUID{}, 0); err == nil {
			t.Fatal("expected listing error to propagate")
		}
	})

	t.Run("release failure skips that order only", func(t *testing.T) {
		s := newSweepStub()
		a := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		b := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.releaseErr[a.Bytes] = errors.New("flash-sale update failed")
		if _, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, pgtype.UUID{}, 0); err != nil {
			t.Fatal(err)
		}
		if s.reservations[s.expired[0].ID.Bytes] != dbgen.InventoryReservationStatusRESERVED || s.orderStatus[a.Bytes] != dbgen.OrderStatusPENDINGPAYMENT {
			t.Fatalf("order a should be untouched: reservation %s order %s", s.reservations[s.expired[0].ID.Bytes], s.orderStatus[a.Bytes])
		}
		if !s.released(b) || s.orderStatus[b.Bytes] != dbgen.OrderStatusCANCELLED {
			t.Fatalf("order b should be released and cancelled: %s", s.orderStatus[b.Bytes])
		}
	})
}

// The sweep reports an order as cancelled only when its savepoint committed
// and CancelPendingOrderForTenant returned a row.
func TestSweepReturnsOnlyCancelledOrders(t *testing.T) {
	tenantID := newPgUUID()
	s := newSweepStub()
	cancelled := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
	alreadyCancelled := s.addOrder(dbgen.OrderStatusCANCELLED) // cancel says ErrNoRows
	paidPayment := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
	s.payments[paidPayment.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPAID}
	failing := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT) // savepoint fails
	s.paymentErr[failing.Bytes] = errors.New("connection reset")
	releaseFails := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT) // release savepoint fails
	s.releaseErr[releaseFails.Bytes] = errors.New("flash-sale update failed")

	page, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, pgtype.UUID{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := page.Cancelled
	if len(got) != 1 || got[0] != cancelled {
		t.Fatalf("cancelled = %v, want only %v", got, cancelled)
	}
	for _, o := range []pgtype.UUID{alreadyCancelled, paidPayment, failing, releaseFails} {
		for _, g := range got {
			if g == o {
				t.Fatalf("order %v reported cancelled", o)
			}
		}
	}
}

func TestCancelOrderWithExpiredStockReportsCancelled(t *testing.T) {
	tenantID := newPgUUID()
	s := newSweepStub()
	pending := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
	paid := s.addOrder(dbgen.OrderStatusPAID)
	if ok, err := cancelOrderWithExpiredStock(context.Background(), s, tenantID, pending); err != nil || !ok {
		t.Fatalf("pending: cancelled=%v err=%v, want true/nil", ok, err)
	}
	if ok, err := cancelOrderWithExpiredStock(context.Background(), s, tenantID, paid); err != nil || ok {
		t.Fatalf("PAID order (cancel ErrNoRows): cancelled=%v err=%v, want false/nil", ok, err)
	}
}

// variantUUID returns a UUID whose first byte is lead, so tests control byte
// order.
func variantUUID(lead byte) pgtype.UUID {
	id := uuid.New()
	id[0] = lead
	return pgtype.UUID{Bytes: id, Valid: true}
}

// The sweep returns stock in variant_id order even when the order's rows were
// listed (by reservation id) in the opposite variant order.
func TestSweepReleasesInVariantOrder(t *testing.T) {
	s := newSweepStub()
	orderID := newPgUUID()
	low, high := variantUUID(0x01), variantUUID(0xf0)
	for _, v := range []pgtype.UUID{high, low} {
		r := dbgen.InventoryReservation{ID: newPgUUID(), OrderID: orderID, VariantID: v, Qty: 1, Status: dbgen.InventoryReservationStatusRESERVED}
		s.expired = append(s.expired, r)
		s.reservations[r.ID.Bytes] = r.Status
	}
	s.orderStatus[orderID.Bytes] = dbgen.OrderStatusPENDINGPAYMENT
	if _, err := sweepExpiredReservations(context.Background(), s, nil, newPgUUID(), pgtype.UUID{}, 0); err != nil {
		t.Fatal(err)
	}
	var stock []string
	for _, c := range s.committed {
		if strings.HasPrefix(c, "stock:") {
			stock = append(stock, strings.TrimPrefix(c, "stock:"))
		}
	}
	want := []string{uuid.UUID(low.Bytes).String(), uuid.UUID(high.Bytes).String()}
	if len(stock) != 2 || stock[0] != want[0] || stock[1] != want[1] {
		t.Fatalf("stock released for %v, want %v", stock, want)
	}
}

func TestReservationOrderSortsByVariant(t *testing.T) {
	low, high := variantUUID(0x01), variantUUID(0xf0)
	items := []dbgen.ListCartItemsRow{{ID: newPgUUID(), VariantID: high, Title: "A"}, {ID: newPgUUID(), VariantID: low, Title: "B"}}
	got := reservationOrder(items)
	if got[0].VariantID != low || got[1].VariantID != high {
		t.Fatalf("reservation order = %v, want low then high", []string{got[0].Title, got[1].Title})
	}
	if items[0].VariantID != high {
		t.Fatal("reservationOrder must not reorder the cart items (order_items keep the cart order)")
	}
}

type fakeCanceledQueries struct {
	userID pgtype.UUID
	email  string
}

func (f fakeCanceledQueries) GetOrderByTenant(_ context.Context, arg dbgen.GetOrderByTenantParams) (dbgen.GetOrderByTenantRow, error) {
	return dbgen.GetOrderByTenantRow{ID: arg.ID, UserID: f.userID}, nil
}

func (f fakeCanceledQueries) GetUserByID(context.Context, pgtype.UUID) (dbgen.GetUserByIDRow, error) {
	return dbgen.GetUserByIDRow{Email: f.email}, nil
}

type recordingStore struct {
	topics   []string
	payloads []map[string]any
}

func (r *recordingStore) InsertDomainEvent(_ context.Context, arg dbgen.InsertDomainEventParams) (dbgen.InsertDomainEventRow, error) {
	var p map[string]any
	_ = json.Unmarshal(arg.Payload, &p)
	r.topics = append(r.topics, arg.Topic)
	r.payloads = append(r.payloads, p)
	return dbgen.InsertDomainEventRow{ID: newPgUUID(), Topic: arg.Topic, AggregateID: arg.AggregateID, Payload: arg.Payload}, nil
}

// The sweep's order.canceled payload: the webhook's keys plus reason and
// source, status EXPIRED, an empty paymentId.
func TestEmitExpiredCancellationsPayload(t *testing.T) {
	store := &recordingStore{}
	userID, orderID := newPgUUID(), newPgUUID()
	emitExpiredCancellations(context.Background(), &events.Bus{Store: store}, fakeCanceledQueries{userID: userID, email: "buyer@example.com"},
		nil, newPgUUID(), []pgtype.UUID{orderID}, events.OrderCanceledSourceReservationSweep)
	if len(store.topics) != 1 || store.topics[0] != events.TopicOrderCanceled {
		t.Fatalf("topics = %v", store.topics)
	}
	want := map[string]any{
		"orderId":   uuid.UUID(orderID.Bytes).String(),
		"paymentId": "",
		"status":    "EXPIRED",
		"userId":    uuid.UUID(userID.Bytes).String(),
		"email":     "buyer@example.com",
		"reason":    "reservation_expired",
		"source":    "reservation_sweep",
	}
	if !reflect.DeepEqual(store.payloads[0], want) {
		t.Fatalf("payload = %v, want %v", store.payloads[0], want)
	}
}

// Batched sweeps page by reservation id: each call lists at most batch rows
// after afterID and reports the last id it listed.
func TestSweepExpiredReservationsBatchPaging(t *testing.T) {
	s := newSweepStub()
	for range 3 {
		s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
	}
	tenantID := newPgUUID()
	first, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, pgtype.UUID{}, 2)
	if err != nil || first.Listed != 2 || len(first.Cancelled) != 2 {
		t.Fatalf("first page = %+v err=%v, want 2 listed/cancelled", first, err)
	}
	second, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, first.LastID, 2)
	if err != nil || second.Listed != 1 || len(second.Cancelled) != 1 {
		t.Fatalf("second page = %+v err=%v, want 1 listed/cancelled", second, err)
	}
	third, err := sweepExpiredReservations(context.Background(), s, nil, tenantID, second.LastID, 2)
	if err != nil || third.Listed != 0 || third.LastID != second.LastID {
		t.Fatalf("third page = %+v err=%v, want empty with unchanged LastID", third, err)
	}
	if s.batchCalls != 3 {
		t.Fatalf("batch query calls = %d, want 3", s.batchCalls)
	}
}
