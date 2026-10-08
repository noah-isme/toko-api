package payment

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

type guardStubQueries struct {
	rows      []dbgen.InventoryReservation
	cancelErr error
	// dbOrderStatus models the order row's current status for the cancel
	// predicate (status = PENDING_PAYMENT). Zero value means PENDING_PAYMENT.
	dbOrderStatus dbgen.OrderStatus

	listTenant     pgtype.UUID
	transitions    int
	stockReleases  int
	flashReleases  int
	paymentExpires int
	cancels        int
}

func (q *guardStubQueries) ListInventoryReservationsByOrderForUpdate(_ context.Context, arg dbgen.ListInventoryReservationsByOrderForUpdateParams) ([]dbgen.InventoryReservation, error) {
	q.listTenant = arg.TenantID
	return q.rows, nil
}

func (q *guardStubQueries) TransitionInventoryReservation(_ context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error) {
	for i := range q.rows {
		if q.rows[i].ID == arg.ID && q.rows[i].Status == arg.FromStatus {
			q.rows[i].Status = arg.ToStatus
			q.transitions++
			return q.rows[i], nil
		}
	}
	return dbgen.InventoryReservation{}, pgx.ErrNoRows
}

func (q *guardStubQueries) ReleaseVariantStock(context.Context, dbgen.ReleaseVariantStockParams) error {
	q.stockReleases++
	return nil
}

func (q *guardStubQueries) ReleaseFlashSaleReservations(context.Context, pgtype.UUID) error {
	q.flashReleases++
	return nil
}

func (q *guardStubQueries) ExpirePendingPaymentsByOrder(context.Context, dbgen.ExpirePendingPaymentsByOrderParams) error {
	q.paymentExpires++
	return nil
}

func (q *guardStubQueries) CancelPendingOrderForTenant(_ context.Context, arg dbgen.CancelPendingOrderForTenantParams) (pgtype.UUID, error) {
	q.cancels++
	if q.cancelErr != nil {
		return pgtype.UUID{}, q.cancelErr
	}
	if q.dbOrderStatus != "" && q.dbOrderStatus != dbgen.OrderStatusPENDINGPAYMENT {
		return pgtype.UUID{}, pgx.ErrNoRows
	}
	q.dbOrderStatus = dbgen.OrderStatusCANCELLED
	return arg.ID, nil
}

func pgUUID() pgtype.UUID { return pgtype.UUID{Bytes: uuid.New(), Valid: true} }

func reservation(status dbgen.InventoryReservationStatus, expiresAt time.Time) dbgen.InventoryReservation {
	return dbgen.InventoryReservation{
		ID: pgUUID(), VariantID: pgUUID(), Qty: 1, Status: status,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	}
}

func TestGuardPayable(t *testing.T) {
	now := time.Now()
	future, past := now.Add(5*time.Minute), now.Add(-time.Minute)
	type counts struct{ transitions, stock, flash, expire, cancel int }

	cases := []struct {
		name        string
		status      dbgen.OrderStatus
		rows        []dbgen.InventoryReservation
		cancelErr   error
		wantCode    string
		wantCounts  counts
		wantNoWrite bool
	}{
		{
			name:   "live reservation is payable",
			status: dbgen.OrderStatusPENDINGPAYMENT,
			rows: []dbgen.InventoryReservation{
				reservation(dbgen.InventoryReservationStatusRESERVED, past),
				reservation(dbgen.InventoryReservationStatusRESERVED, future),
			},
			wantNoWrite: true,
		},
		{
			name:   "all expired releases and cancels",
			status: dbgen.OrderStatusPENDINGPAYMENT,
			rows: []dbgen.InventoryReservation{
				reservation(dbgen.InventoryReservationStatusRESERVED, past),
			},
			wantCode:   CodeReservationExpired,
			wantCounts: counts{transitions: 1, stock: 1, flash: 1, expire: 1, cancel: 1},
		},
		{
			name:   "released and committed rows are not released again",
			status: dbgen.OrderStatusPENDINGPAYMENT,
			rows: []dbgen.InventoryReservation{
				reservation(dbgen.InventoryReservationStatusRELEASED, future),
				reservation(dbgen.InventoryReservationStatusCOMMITTED, future),
			},
			wantCode:   CodeReservationExpired,
			wantCounts: counts{flash: 1, expire: 1, cancel: 1},
		},
		{
			name:   "all committed is not payable",
			status: dbgen.OrderStatusPENDINGPAYMENT,
			rows: []dbgen.InventoryReservation{
				reservation(dbgen.InventoryReservationStatusCOMMITTED, future),
			},
			wantCode:    CodeOrderNotPayable,
			wantNoWrite: true,
		},
		{
			name:        "zero reservation rows are treated as live",
			status:      dbgen.OrderStatusPENDINGPAYMENT,
			wantNoWrite: true,
		},
		{
			name:   "cancel not allowed is skipped",
			status: dbgen.OrderStatusPENDINGPAYMENT,
			rows: []dbgen.InventoryReservation{
				reservation(dbgen.InventoryReservationStatusEXPIRED, past),
			},
			cancelErr:  pgx.ErrNoRows,
			wantCode:   CodeReservationExpired,
			wantCounts: counts{flash: 1, expire: 1, cancel: 1},
		},
		{
			name:        "paid order is not payable",
			status:      dbgen.OrderStatusPAID,
			rows:        []dbgen.InventoryReservation{reservation(dbgen.InventoryReservationStatusRESERVED, future)},
			wantCode:    CodeOrderNotPayable,
			wantNoWrite: true,
		},
		{
			name:        "cancelled order is not payable",
			status:      dbgen.OrderStatusCANCELLED,
			rows:        []dbgen.InventoryReservation{reservation(dbgen.InventoryReservationStatusRESERVED, future)},
			wantCode:    CodeOrderNotPayable,
			wantNoWrite: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := &guardStubQueries{rows: tc.rows, cancelErr: tc.cancelErr}
			tenantID := pgUUID()
			order := dbgen.Order{ID: pgUUID(), TenantID: tenantID, Status: tc.status}
			_, err := guardPayable(context.Background(), q, tenantID, order, now)
			if q.listTenant != tenantID {
				t.Fatalf("reservations not locked with the caller's tenant")
			}
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("expected nil, got %v", err)
				}
			} else {
				var appErr *common.AppError
				if !errors.As(err, &appErr) {
					t.Fatalf("expected AppError %s, got %v", tc.wantCode, err)
				}
				if appErr.Code != tc.wantCode || appErr.HTTPStatus != http.StatusConflict {
					t.Fatalf("got %s/%d, want %s/409", appErr.Code, appErr.HTTPStatus, tc.wantCode)
				}
			}
			got := counts{q.transitions, q.stockReleases, q.flashReleases, q.paymentExpires, q.cancels}
			if tc.wantNoWrite && got != (counts{}) {
				t.Fatalf("expected no writes, got %+v", got)
			}
			if !tc.wantNoWrite && got != tc.wantCounts {
				t.Fatalf("got %+v, want %+v", got, tc.wantCounts)
			}
		})
	}
}

// A stale read can show PENDING_PAYMENT while a webhook has already moved the
// order to PAID. The cancel step must then be a no-op (ErrNoRows -> skipped)
// and never turn a PAID order into CANCELLED.
func TestGuardPayableNeverCancelsPaidOrder(t *testing.T) {
	q := &guardStubQueries{
		rows:          []dbgen.InventoryReservation{reservation(dbgen.InventoryReservationStatusRESERVED, time.Now().Add(-time.Minute))},
		dbOrderStatus: dbgen.OrderStatusPAID,
	}
	staleOrder := dbgen.Order{ID: pgUUID(), Status: dbgen.OrderStatusPENDINGPAYMENT}
	_, err := guardPayable(context.Background(), q, pgUUID(), staleOrder, time.Now())
	var appErr *common.AppError
	if !errors.As(err, &appErr) || appErr.Code != CodeReservationExpired {
		t.Fatalf("expected RESERVATION_EXPIRED, got %v", err)
	}
	if q.cancels != 1 {
		t.Fatalf("cancel attempts = %d, want 1", q.cancels)
	}
	if q.dbOrderStatus != dbgen.OrderStatusPAID {
		t.Fatalf("order status = %s, want PAID (must never be cancelled)", q.dbOrderStatus)
	}
}

func TestGuardPayablePropagatesCancelFailure(t *testing.T) {
	boom := errors.New("boom")
	q := &guardStubQueries{
		rows:      []dbgen.InventoryReservation{reservation(dbgen.InventoryReservationStatusRESERVED, time.Now().Add(-time.Minute))},
		cancelErr: boom,
	}
	order := dbgen.Order{ID: pgUUID(), Status: dbgen.OrderStatusPENDINGPAYMENT}
	_, err := guardPayable(context.Background(), q, pgUUID(), order, time.Now())
	if !errors.Is(err, boom) || common.IsAppError(err) {
		t.Fatalf("expected wrapped database error, got %v", err)
	}
}

func TestGuardPayableReturnsEarliestLiveExpiry(t *testing.T) {
	now := time.Now()
	early, late := now.Add(3*time.Minute), now.Add(10*time.Minute)
	q := &guardStubQueries{rows: []dbgen.InventoryReservation{
		reservation(dbgen.InventoryReservationStatusRESERVED, late),
		reservation(dbgen.InventoryReservationStatusRESERVED, now.Add(-time.Minute)),
		reservation(dbgen.InventoryReservationStatusRESERVED, early),
	}}
	order := dbgen.Order{ID: pgUUID(), Status: dbgen.OrderStatusPENDINGPAYMENT}
	liveUntil, err := guardPayable(context.Background(), q, pgUUID(), order, now)
	if err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if !liveUntil.Equal(early) {
		t.Fatalf("liveUntil = %v, want %v", liveUntil, early)
	}
	liveUntil, err = guardPayable(context.Background(), &guardStubQueries{}, pgUUID(), order, now)
	if err != nil || !liveUntil.IsZero() {
		t.Fatalf("zero rows: liveUntil=%v err=%v, want zero/nil", liveUntil, err)
	}
}

func TestCapIntentTTL(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name      string
		ttl       time.Duration
		liveUntil time.Time
		want      time.Duration
	}{
		{"no reservation keeps ttl", 15 * time.Minute, time.Time{}, 15 * time.Minute},
		{"capped at remaining reservation time", 15 * time.Minute, now.Add(7 * time.Minute), 7 * time.Minute},
		{"reservation outlives ttl", 15 * time.Minute, now.Add(time.Hour), 15 * time.Minute},
		{"floor of one minute", 15 * time.Minute, now.Add(10 * time.Second), time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := capIntentTTL(tc.ttl, tc.liveUntil, now); got != tc.want {
				t.Fatalf("capIntentTTL = %v, want %v", got, tc.want)
			}
		})
	}
}
