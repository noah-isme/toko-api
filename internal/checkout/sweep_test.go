package checkout

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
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
		if err := cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{o}); err != nil {
			t.Fatal(err)
		}
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusCANCELLED {
			t.Fatalf("order status %s, want CANCELLED", s.orderStatus[o.Bytes])
		}
	})

	t.Run("pending order with pending payment is cancelled and payment expired", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.payments[o.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPENDING}
		if err := cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{o}); err != nil {
			t.Fatal(err)
		}
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusCANCELLED || s.payments[o.Bytes].Status != dbgen.PaymentStatusEXPIRED {
			t.Fatalf("got order %s payment %s", s.orderStatus[o.Bytes], s.payments[o.Bytes].Status)
		}
	})

	t.Run("paid payment leaves order untouched", func(t *testing.T) {
		s := newSweepStub()
		o := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.payments[o.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPAID}
		if err := cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{o}); err != nil {
			t.Fatal(err)
		}
		if s.orderStatus[o.Bytes] != dbgen.OrderStatusPENDINGPAYMENT || s.payments[o.Bytes].Status != dbgen.PaymentStatusPAID {
			t.Fatalf("got order %s payment %s", s.orderStatus[o.Bytes], s.payments[o.Bytes].Status)
		}
	})

	t.Run("PAID order is never cancelled, even without a PAID payment row", func(t *testing.T) {
		s := newSweepStub()
		withoutPayment := s.addOrder(dbgen.OrderStatusPAID)
		withPending := s.addOrder(dbgen.OrderStatusPAID)
		s.payments[withPending.Bytes] = dbgen.Payment{Status: dbgen.PaymentStatusPENDING}
		if err := cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{withoutPayment, withPending}); err != nil {
			t.Fatal(err)
		}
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
		if err := sweepExpiredReservations(context.Background(), s, nil, tenantID); err != nil {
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
		if err := cancelOrdersWithExpiredStock(context.Background(), s, &logger, tenantID, []pgtype.UUID{o}); err != nil {
			t.Fatalf("expected nil, got %v", err)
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
		if err := cancelOrdersWithExpiredStock(context.Background(), s, nil, tenantID, []pgtype.UUID{a, b}); err != nil {
			t.Fatal(err)
		}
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
		if err := sweepExpiredReservations(context.Background(), s, nil, tenantID); err == nil {
			t.Fatal("expected listing error to propagate")
		}
	})

	t.Run("release failure skips that order only", func(t *testing.T) {
		s := newSweepStub()
		a := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		b := s.addOrder(dbgen.OrderStatusPENDINGPAYMENT)
		s.releaseErr[a.Bytes] = errors.New("flash-sale update failed")
		if err := sweepExpiredReservations(context.Background(), s, nil, tenantID); err != nil {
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
