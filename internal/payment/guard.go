package payment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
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
//
// The result's Cancelled is true only when the RESERVATION_EXPIRED path's
// PENDING_PAYMENT -> CANCELLED transition returned a row.
func guardPayable(ctx context.Context, q intentTxQueries, tenantID pgtype.UUID, order dbgen.Order, now time.Time) (guardResult, error) {
	rows, err := q.ListInventoryReservationsByOrderForUpdate(ctx, dbgen.ListInventoryReservationsByOrderForUpdateParams{TenantID: tenantID, OrderID: order.ID})
	if err != nil {
		return guardResult{}, fmt.Errorf("lock reservations: %w", err)
	}
	if order.Status == dbgen.OrderStatusPAID {
		return guardResult{}, errOrderNotPayable("pesanan ini sudah dibayar")
	}
	if order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		return guardResult{}, errOrderNotPayable(fmt.Sprintf("order status %s does not allow payment", order.Status))
	}
	if len(rows) == 0 {
		return guardResult{}, nil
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
		return guardResult{LiveUntil: liveUntil}, nil
	}
	if allCommitted {
		return guardResult{}, errOrderNotPayable("pesanan ini sudah dibayar")
	}

	// Release in variant_id order, like checkout and every other release path,
	// so concurrent transactions lock product_variants rows in one order.
	for _, r := range sortedByVariant(rows) {
		if r.Status != dbgen.InventoryReservationStatusRESERVED {
			continue
		}
		if _, err := q.TransitionInventoryReservation(ctx, dbgen.TransitionInventoryReservationParams{
			ID: r.ID, FromStatus: dbgen.InventoryReservationStatusRESERVED, ToStatus: dbgen.InventoryReservationStatusRELEASED,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return guardResult{}, fmt.Errorf("release reservation: %w", err)
		}
		if err := q.ReleaseVariantStock(ctx, dbgen.ReleaseVariantStockParams{ID: r.VariantID, Qty: r.Qty}); err != nil {
			return guardResult{}, fmt.Errorf("release variant stock: %w", err)
		}
	}
	if err := q.ReleaseFlashSaleReservations(ctx, order.ID); err != nil {
		return guardResult{}, fmt.Errorf("release flash-sale reservations: %w", err)
	}
	if err := q.ExpirePendingPaymentsByOrder(ctx, dbgen.ExpirePendingPaymentsByOrderParams{TenantID: tenantID, OrderID: order.ID}); err != nil {
		return guardResult{}, fmt.Errorf("expire pending payments: %w", err)
	}
	var res guardResult
	if _, err := q.CancelPendingOrderForTenant(ctx, dbgen.CancelPendingOrderForTenantParams{
		TenantID: tenantID, ID: order.ID,
	}); err == nil {
		res.Cancelled = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return guardResult{}, fmt.Errorf("cancel order: %w", err)
	}
	return res, errReservationExpired()
}

// guardResult is what guardPayable learned: the earliest live reservation
// expiry (zero when the order has no rows) and whether it cancelled the order.
type guardResult struct {
	LiveUntil time.Time
	Cancelled bool
}

// sortedByVariant returns a copy of rows ordered by variant_id, then id.
func sortedByVariant(rows []dbgen.InventoryReservation) []dbgen.InventoryReservation {
	out := append([]dbgen.InventoryReservation(nil), rows...)
	sort.SliceStable(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].VariantID.Bytes[:], out[j].VariantID.Bytes[:]); c != 0 {
			return c < 0
		}
		return bytes.Compare(out[i].ID.Bytes[:], out[j].ID.Bytes[:]) < 0
	})
	return out
}

// runPayableGuard runs guardPayable in its own transaction. A RESERVATION_EXPIRED
// or ORDER_NOT_PAYABLE result is committed (the release/cancel writes must
// persist) and then returned; any other error rolls back. The guard's result
// is passed through: the earliest live reservation expiry on success, and
// whether the committed writes cancelled the order.
func (s *Service) runPayableGuard(ctx context.Context, tenantID pgtype.UUID, order dbgen.Order) (guardResult, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return guardResult{}, fmt.Errorf("begin payable guard: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, guardErr := guardPayable(ctx, s.Q.WithTx(tx), tenantID, order, time.Now())
	var appErr *common.AppError
	if guardErr != nil && !errors.As(guardErr, &appErr) {
		return guardResult{}, guardErr
	}
	if err := tx.Commit(ctx); err != nil {
		return guardResult{}, fmt.Errorf("commit payable guard: %w", err)
	}
	return res, guardErr
}

// emitGuardCancellation announces order.canceled (source intent_guard) after
// the guard transaction committed a cancellation. Synchronous: one event.
func (s *Service) emitGuardCancellation(ctx context.Context, order dbgen.Order) {
	if s.Events == nil {
		return
	}
	ev := events.OrderCanceled{
		OrderID: order.ID,
		Status:  string(dbgen.PaymentStatusEXPIRED),
		UserID:  order.UserID,
		Reason:  events.OrderCanceledReasonReservationExpired,
		Source:  events.OrderCanceledSourceIntentGuard,
	}
	if order.UserID.Valid && s.Q != nil {
		if user, err := s.Q.GetUserByID(ctx, order.UserID); err == nil {
			ev.Email = user.Email
		}
	}
	if _, err := s.Events.Emit(ctx, events.TopicOrderCanceled, order.ID, events.OrderCanceledPayload(ev)); err != nil && s.Logger != nil {
		s.Logger.Warn().Err(err).Str("orderId", cart.UUIDString(order.ID)).Msg("payment: emit order.canceled failed")
	}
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
