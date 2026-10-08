package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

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
	ListExpiredInventoryReservationsForTenantBatch(ctx context.Context, arg dbgen.ListExpiredInventoryReservationsForTenantBatchParams) ([]dbgen.InventoryReservation, error)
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

// sweepPage is the outcome of one sweepExpiredReservations call.
type sweepPage struct {
	// Cancelled lists the orders actually cancelled: their savepoint committed
	// and the PENDING_PAYMENT -> CANCELLED transition returned a row.
	Cancelled []pgtype.UUID
	// Listed is the number of expired reservations the listing returned and
	// LastID the highest of their ids (unchanged afterID when none), so a
	// batched caller can page with id > LastID.
	Listed int
	LastID pgtype.UUID
}

// sweepExpiredReservations expires the tenant's lapsed RESERVED rows, returns
// their stock and flash-sale quota, and then cancels the affected orders.
// Lock order is the global one: the listing locks every expired reservation
// (ORDER BY id) first; payment and order rows are locked per order afterwards.
// Only the listing itself can fail the caller's checkout; each order's release
// and cancel run in savepoints that are rolled back and logged on error.
//
// batch <= 0 lists every expired row (the in-checkout sweep); batch > 0 lists
// at most batch rows with id > afterID (the worker's keyset-paged sweep; an
// invalid afterID starts from the lowest id). The caller announces
// order.canceled for the returned Cancelled orders once its transaction
// commits.
func sweepExpiredReservations(ctx context.Context, q sweepQueries, logger *zerolog.Logger, tenantID, afterID pgtype.UUID, batch int) (sweepPage, error) {
	var (
		expired []dbgen.InventoryReservation
		err     error
	)
	if batch > 0 {
		if !afterID.Valid {
			afterID = pgtype.UUID{Valid: true} // all-zero uuid sorts first
		}
		expired, err = q.ListExpiredInventoryReservationsForTenantBatch(ctx, dbgen.ListExpiredInventoryReservationsForTenantBatchParams{
			TenantID: tenantID, AfterID: afterID, LimitValue: int32(min(batch, math.MaxInt32)),
		})
	} else {
		expired, err = q.ListExpiredInventoryReservationsForTenant(ctx, tenantID)
	}
	if err != nil {
		return sweepPage{}, fmt.Errorf("list expired reservations: %w", err)
	}
	page := sweepPage{Listed: len(expired), LastID: afterID}
	if len(expired) > 0 {
		page.LastID = expired[len(expired)-1].ID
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
	page.Cancelled = cancelOrdersWithExpiredStock(ctx, q, logger, tenantID, released)
	return page, nil
}

// releaseExpiredRows expires the order's rows and returns their stock. Rows
// are processed in variant_id order (then id), the order checkout reserves
// and every other release path uses, so concurrent transactions lock
// product_variants rows in one order.
func releaseExpiredRows(ctx context.Context, q sweepQueries, orderID pgtype.UUID, rows []dbgen.InventoryReservation) error {
	for _, r := range sortedByVariant(rows) {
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

// reservationOrder returns a copy of the cart items ordered by variant_id
// (then cart item id): checkout reserves stock in the same variant order the
// release paths use.
func reservationOrder(items []dbgen.ListCartItemsRow) []dbgen.ListCartItemsRow {
	out := append([]dbgen.ListCartItemsRow(nil), items...)
	sort.SliceStable(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].VariantID.Bytes[:], out[j].VariantID.Bytes[:]); c != 0 {
			return c < 0
		}
		return bytes.Compare(out[i].ID.Bytes[:], out[j].ID.Bytes[:]) < 0
	})
	return out
}

// cancelOrdersWithExpiredStock cancels each order whose stock the sweep just
// released, unless it already has a PAID payment. Per order, inside its own
// savepoint: lock the latest payment, expire PENDING payments, then move the
// order to CANCELLED only if it is still PENDING_PAYMENT. A failure is logged and
// the order skipped; the function itself never fails the checkout. It returns
// the orders that were cancelled: savepoint committed and the transition
// returned a row.
func cancelOrdersWithExpiredStock(ctx context.Context, q sweepQueries, logger *zerolog.Logger, tenantID pgtype.UUID, orderIDs []pgtype.UUID) []pgtype.UUID {
	var cancelledIDs []pgtype.UUID
	for _, orderID := range orderIDs {
		var cancelled bool
		err := q.InSavepoint(ctx, func(sq sweepQueries) error {
			var err error
			cancelled, err = cancelOrderWithExpiredStock(ctx, sq, tenantID, orderID)
			return err
		})
		if err != nil {
			logWarn(logger, err, orderID, "checkout sweep: cancelling order with expired stock failed; order skipped")
			continue
		}
		if cancelled {
			cancelledIDs = append(cancelledIDs, orderID)
		}
	}
	return cancelledIDs
}

// cancelOrderWithExpiredStock reports cancelled == true only when
// CancelPendingOrderForTenant returned a row.
func cancelOrderWithExpiredStock(ctx context.Context, q sweepQueries, tenantID, orderID pgtype.UUID) (bool, error) {
	pay, err := q.GetLatestPaymentByOrderForTenant(ctx, dbgen.GetLatestPaymentByOrderForTenantParams{TenantID: tenantID, OrderID: orderID})
	switch {
	case err == nil:
		if pay.Status == dbgen.PaymentStatusPAID {
			return false, nil
		}
	case errors.Is(err, pgx.ErrNoRows):
		// No payment yet: proceed to cancel.
	default:
		return false, fmt.Errorf("lock latest payment: %w", err)
	}
	if err := q.ExpirePendingPaymentsByOrder(ctx, dbgen.ExpirePendingPaymentsByOrderParams{TenantID: tenantID, OrderID: orderID}); err != nil {
		return false, fmt.Errorf("expire pending payments: %w", err)
	}
	if _, err := q.CancelPendingOrderForTenant(ctx, dbgen.CancelPendingOrderForTenantParams{
		TenantID: tenantID, ID: orderID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Not cancellable (already CANCELLED, PAID, ...): skip.
			return false, nil
		}
		return false, fmt.Errorf("cancel order: %w", err)
	}
	return true, nil
}

func logWarn(logger *zerolog.Logger, err error, orderID pgtype.UUID, msg string) {
	if logger == nil {
		return
	}
	logger.Warn().Err(err).Str("orderId", cart.UUIDString(orderID)).Msg(msg)
}
