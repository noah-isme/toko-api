package checkout

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/cart"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// sweepQueries is the slice of *dbgen.Queries the expired-reservation sweep
// needs, plus InSavepoint, which runs fn on a nested transaction so that one
// order's failure is rolled back on its own instead of poisoning the outer
// checkout transaction (a failed statement puts a Postgres tx in 25P02).
type sweepQueries interface {
	ListExpiredInventoryReservationsForTenant(ctx context.Context, tenantID pgtype.UUID) ([]dbgen.InventoryReservation, error)
	TransitionInventoryReservation(ctx context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error)
	ReleaseVariantStock(ctx context.Context, arg dbgen.ReleaseVariantStockParams) error
	ReleaseFlashSaleReservations(ctx context.Context, orderID pgtype.UUID) error
	GetLatestPaymentByOrderForTenant(ctx context.Context, arg dbgen.GetLatestPaymentByOrderForTenantParams) (dbgen.Payment, error)
	ExpirePendingPaymentsByOrder(ctx context.Context, arg dbgen.ExpirePendingPaymentsByOrderParams) error
	CancelPendingOrderForTenant(ctx context.Context, arg dbgen.CancelPendingOrderForTenantParams) (pgtype.UUID, error)
	InSavepoint(ctx context.Context, fn func(q sweepQueries) error) error
}

// txSweepQueries binds the generated queries to a transaction and opens pgx
// nested transactions (SAVEPOINTs) on it.
type txSweepQueries struct {
	*dbgen.Queries
	tx pgx.Tx
}

func newTxSweepQueries(q *dbgen.Queries, tx pgx.Tx) txSweepQueries {
	return txSweepQueries{Queries: q.WithTx(tx), tx: tx}
}

func (t txSweepQueries) InSavepoint(ctx context.Context, fn func(q sweepQueries) error) error {
	sp, err := t.tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("savepoint: %w", err)
	}
	if err := fn(newTxSweepQueries(t.Queries, sp)); err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return errors.Join(err, fmt.Errorf("rollback savepoint: %w", rbErr))
		}
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("release savepoint: %w", err)
	}
	return nil
}

// sweepExpiredReservations expires the tenant's lapsed RESERVED rows, returns
// their stock and flash-sale quota, and then cancels the affected orders.
// Lock order is the global one: the listing locks every expired reservation
// (ORDER BY id) first; payment and order rows are locked per order afterwards.
// Only the listing itself can fail the caller's checkout; each order's release
// and cancel run in savepoints that are rolled back and logged on error.
func sweepExpiredReservations(ctx context.Context, q sweepQueries, logger *zerolog.Logger, tenantID pgtype.UUID) error {
	expired, err := q.ListExpiredInventoryReservationsForTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list expired reservations: %w", err)
	}
	var orderIDs []pgtype.UUID
	byOrder := map[[16]byte][]dbgen.InventoryReservation{}
	for _, r := range expired {
		if _, seen := byOrder[r.OrderID.Bytes]; !seen {
			orderIDs = append(orderIDs, r.OrderID)
		}
		byOrder[r.OrderID.Bytes] = append(byOrder[r.OrderID.Bytes], r)
	}
	released := make([]pgtype.UUID, 0, len(orderIDs))
	for _, orderID := range orderIDs {
		rows := byOrder[orderID.Bytes]
		err := q.InSavepoint(ctx, func(sq sweepQueries) error {
			return releaseExpiredRows(ctx, sq, orderID, rows)
		})
		if err != nil {
			logWarn(logger, err, orderID, "checkout sweep: releasing expired reservations failed; order skipped")
			continue
		}
		released = append(released, orderID)
	}
	return cancelOrdersWithExpiredStock(ctx, q, logger, tenantID, released)
}

func releaseExpiredRows(ctx context.Context, q sweepQueries, orderID pgtype.UUID, rows []dbgen.InventoryReservation) error {
	for _, r := range rows {
		if _, err := q.TransitionInventoryReservation(ctx, dbgen.TransitionInventoryReservationParams{
			ID: r.ID, FromStatus: dbgen.InventoryReservationStatusRESERVED, ToStatus: dbgen.InventoryReservationStatusEXPIRED,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return fmt.Errorf("expire reservation: %w", err)
		}
		if err := q.ReleaseVariantStock(ctx, dbgen.ReleaseVariantStockParams{ID: r.VariantID, Qty: r.Qty}); err != nil {
			return fmt.Errorf("release variant stock: %w", err)
		}
	}
	if err := q.ReleaseFlashSaleReservations(ctx, orderID); err != nil {
		return fmt.Errorf("release flash-sale reservations: %w", err)
	}
	return nil
}

// cancelOrdersWithExpiredStock cancels each order whose stock the sweep just
// released, unless it already has a PAID payment. Per order, inside its own
// savepoint: lock the latest payment, expire PENDING payments, then move the
// order to CANCELLED only if it is still PENDING_PAYMENT. A failure is logged and
// the order skipped; the function itself never fails the checkout.
func cancelOrdersWithExpiredStock(ctx context.Context, q sweepQueries, logger *zerolog.Logger, tenantID pgtype.UUID, orderIDs []pgtype.UUID) error {
	for _, orderID := range orderIDs {
		err := q.InSavepoint(ctx, func(sq sweepQueries) error {
			return cancelOrderWithExpiredStock(ctx, sq, tenantID, orderID)
		})
		if err != nil {
			logWarn(logger, err, orderID, "checkout sweep: cancelling order with expired stock failed; order skipped")
		}
	}
	return nil
}

func cancelOrderWithExpiredStock(ctx context.Context, q sweepQueries, tenantID, orderID pgtype.UUID) error {
	pay, err := q.GetLatestPaymentByOrderForTenant(ctx, dbgen.GetLatestPaymentByOrderForTenantParams{TenantID: tenantID, OrderID: orderID})
	switch {
	case err == nil:
		if pay.Status == dbgen.PaymentStatusPAID {
			return nil
		}
	case errors.Is(err, pgx.ErrNoRows):
		// No payment yet: proceed to cancel.
	default:
		return fmt.Errorf("lock latest payment: %w", err)
	}
	if err := q.ExpirePendingPaymentsByOrder(ctx, dbgen.ExpirePendingPaymentsByOrderParams{TenantID: tenantID, OrderID: orderID}); err != nil {
		return fmt.Errorf("expire pending payments: %w", err)
	}
	if _, err := q.CancelPendingOrderForTenant(ctx, dbgen.CancelPendingOrderForTenantParams{
		TenantID: tenantID, ID: orderID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Not cancellable (already CANCELLED, PAID, ...): skip.
			return nil
		}
		return fmt.Errorf("cancel order: %w", err)
	}
	return nil
}

func logWarn(logger *zerolog.Logger, err error, orderID pgtype.UUID, msg string) {
	if logger == nil {
		return
	}
	logger.Warn().Err(err).Str("orderId", cart.UUIDString(orderID)).Msg(msg)
}
