package payment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// Error codes returned by CreateIntent when an order cannot take a payment.
const (
	CodeReservationExpired = "RESERVATION_EXPIRED"
	CodeOrderNotPayable    = "ORDER_NOT_PAYABLE"
)

// intentTxQueries is the slice of *dbgen.Queries the payable guard runs inside
// its transaction. Every query here is tenant-scoped.
type intentTxQueries interface {
	ListInventoryReservationsByOrderForUpdate(ctx context.Context, arg dbgen.ListInventoryReservationsByOrderForUpdateParams) ([]dbgen.InventoryReservation, error)
	TransitionInventoryReservation(ctx context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error)
	ReleaseVariantStock(ctx context.Context, arg dbgen.ReleaseVariantStockParams) error
	ReleaseFlashSaleReservations(ctx context.Context, orderID pgtype.UUID) error
	ExpirePendingPaymentsByOrder(ctx context.Context, arg dbgen.ExpirePendingPaymentsByOrderParams) error
	CancelPendingOrderForTenant(ctx context.Context, arg dbgen.CancelPendingOrderForTenantParams) (pgtype.UUID, error)
}

var _ intentTxQueries = (*dbgen.Queries)(nil)

func errOrderNotPayable(message string) *common.AppError {
	return common.NewAppError(CodeOrderNotPayable, message, http.StatusConflict, nil)
}

func errReservationExpired() *common.AppError {
	return common.NewAppError(CodeReservationExpired, "stok untuk pesanan ini sudah tidak dipesan; silakan pesan ulang", http.StatusConflict, nil)
}

// guardPayable decides, under row locks, whether order may get a payment
// intent. Lock order is the global one: reservations (ORDER BY id), then
// payment rows, then the order row.
//
//   - at least one RESERVED row with expires_at > now, or no rows at all: nil,
//     returning the earliest expires_at among the live rows (zero time when
//     there are no rows) so the caller can cap the provider intent's expiry;
//   - the order is PAID, or every row is COMMITTED: ORDER_NOT_PAYABLE, no writes;
//   - otherwise (no live reservation): still-RESERVED rows are released, the
//     flash-sale quota is released, PENDING payments are expired, the order is
//     cancelled when the transition is allowed, and RESERVATION_EXPIRED is
//     returned. The caller commits these writes before returning the error.
//
// Any other error is a database failure; the caller rolls back.
func guardPayable(ctx context.Context, q intentTxQueries, tenantID pgtype.UUID, order dbgen.Order, now time.Time) (time.Time, error) {
	rows, err := q.ListInventoryReservationsByOrderForUpdate(ctx, dbgen.ListInventoryReservationsByOrderForUpdateParams{TenantID: tenantID, OrderID: order.ID})
	if err != nil {
		return time.Time{}, fmt.Errorf("lock reservations: %w", err)
	}
	if order.Status == dbgen.OrderStatusPAID {
		return time.Time{}, errOrderNotPayable("pesanan ini sudah dibayar")
	}
	if order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		return time.Time{}, errOrderNotPayable(fmt.Sprintf("order status %s does not allow payment", order.Status))
	}
	if len(rows) == 0 {
		return time.Time{}, nil
	}
	allCommitted := true
	var liveUntil time.Time
	for _, r := range rows {
		if r.Status == dbgen.InventoryReservationStatusRESERVED && r.ExpiresAt.Valid && r.ExpiresAt.Time.After(now) {
			if liveUntil.IsZero() || r.ExpiresAt.Time.Before(liveUntil) {
				liveUntil = r.ExpiresAt.Time
			}
		}
		if r.Status != dbgen.InventoryReservationStatusCOMMITTED {
			allCommitted = false
		}
	}
	if !liveUntil.IsZero() {
		return liveUntil, nil
	}
	if allCommitted {
		return time.Time{}, errOrderNotPayable("pesanan ini sudah dibayar")
	}

	for _, r := range rows {
		if r.Status != dbgen.InventoryReservationStatusRESERVED {
			continue
		}
		if _, err := q.TransitionInventoryReservation(ctx, dbgen.TransitionInventoryReservationParams{
			ID: r.ID, FromStatus: dbgen.InventoryReservationStatusRESERVED, ToStatus: dbgen.InventoryReservationStatusRELEASED,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return time.Time{}, fmt.Errorf("release reservation: %w", err)
		}
		if err := q.ReleaseVariantStock(ctx, dbgen.ReleaseVariantStockParams{ID: r.VariantID, Qty: r.Qty}); err != nil {
			return time.Time{}, fmt.Errorf("release variant stock: %w", err)
		}
	}
	if err := q.ReleaseFlashSaleReservations(ctx, order.ID); err != nil {
		return time.Time{}, fmt.Errorf("release flash-sale reservations: %w", err)
	}
	if err := q.ExpirePendingPaymentsByOrder(ctx, dbgen.ExpirePendingPaymentsByOrderParams{TenantID: tenantID, OrderID: order.ID}); err != nil {
		return time.Time{}, fmt.Errorf("expire pending payments: %w", err)
	}
	if _, err := q.CancelPendingOrderForTenant(ctx, dbgen.CancelPendingOrderForTenantParams{
		TenantID: tenantID, ID: order.ID,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, fmt.Errorf("cancel order: %w", err)
	}
	return time.Time{}, errReservationExpired()
}

// runPayableGuard runs guardPayable in its own transaction. A RESERVATION_EXPIRED
// or ORDER_NOT_PAYABLE result is committed (the release/cancel writes must
// persist) and then returned; any other error rolls back. On success it returns
// the earliest live reservation expiry (zero when the order has no rows).
func (s *Service) runPayableGuard(ctx context.Context, tenantID pgtype.UUID, order dbgen.Order) (time.Time, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return time.Time{}, fmt.Errorf("begin payable guard: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	liveUntil, guardErr := guardPayable(ctx, s.Q.WithTx(tx), tenantID, order, time.Now())
	var appErr *common.AppError
	if guardErr != nil && !errors.As(guardErr, &appErr) {
		return time.Time{}, guardErr
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, fmt.Errorf("commit payable guard: %w", err)
	}
	return liveUntil, guardErr
}

// capIntentTTL limits an intent's lifetime to the remaining time of the
// order's live stock reservation, with a floor of one minute (Midtrans' minimum
// expiry unit). A zero liveUntil (no reservation rows) leaves ttl unchanged.
func capIntentTTL(ttl time.Duration, liveUntil, now time.Time) time.Duration {
	if liveUntil.IsZero() {
		return ttl
	}
	remaining := liveUntil.Sub(now)
	if remaining < ttl {
		ttl = remaining
	}
	if ttl < time.Minute {
		ttl = time.Minute
	}
	return ttl
}
