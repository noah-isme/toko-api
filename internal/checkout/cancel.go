package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// CancelQueries is the slice of *dbgen.Queries CancelPendingOrder needs. Bind
// it to the caller's transaction (dbgen.New(pool).WithTx(tx)).
type CancelQueries interface {
	ListInventoryReservationsByOrderForUpdate(ctx context.Context, arg dbgen.ListInventoryReservationsByOrderForUpdateParams) ([]dbgen.InventoryReservation, error)
	TransitionInventoryReservation(ctx context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error)
	ReleaseVariantStock(ctx context.Context, arg dbgen.ReleaseVariantStockParams) error
	ReleaseFlashSaleReservations(ctx context.Context, orderID pgtype.UUID) error
	ExpirePendingPaymentsByOrder(ctx context.Context, arg dbgen.ExpirePendingPaymentsByOrderParams) error
	CancelPendingOrderForTenant(ctx context.Context, arg dbgen.CancelPendingOrderForTenantParams) (pgtype.UUID, error)
}

// CancelPendingOrder cancels a PENDING_PAYMENT order of tenantID and gives
// back what it holds: still-RESERVED reservations become RELEASED and their
// stock is returned, the flash-sale quota is released and PENDING payments are
// expired. Lock order is the global one: reservations (ORDER BY id), then
// payment rows, then the order row; variant rows are updated in variant_id
// order so a concurrent checkout or sweep locks them in the same order.
//
// cancelled is false (with a nil error) when the order is no longer
// PENDING_PAYMENT by the time its row is locked; the caller must then roll the
// transaction back, because the release writes above already ran.
func CancelPendingOrder(ctx context.Context, q CancelQueries, tenantID, orderID pgtype.UUID) (bool, error) {
	rows, err := q.ListInventoryReservationsByOrderForUpdate(ctx, dbgen.ListInventoryReservationsByOrderForUpdateParams{TenantID: tenantID, OrderID: orderID})
	if err != nil {
		return false, fmt.Errorf("lock reservations: %w", err)
	}
	released := make([]dbgen.InventoryReservation, 0, len(rows))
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
			return false, fmt.Errorf("release reservation: %w", err)
		}
		released = append(released, r)
	}
	sort.SliceStable(released, func(i, j int) bool {
		return bytes.Compare(released[i].VariantID.Bytes[:], released[j].VariantID.Bytes[:]) < 0
	})
	for _, r := range released {
		if err := q.ReleaseVariantStock(ctx, dbgen.ReleaseVariantStockParams{ID: r.VariantID, Qty: r.Qty}); err != nil {
			return false, fmt.Errorf("release variant stock: %w", err)
		}
	}
	if err := q.ReleaseFlashSaleReservations(ctx, orderID); err != nil {
		return false, fmt.Errorf("release flash-sale reservations: %w", err)
	}
	if err := q.ExpirePendingPaymentsByOrder(ctx, dbgen.ExpirePendingPaymentsByOrderParams{TenantID: tenantID, OrderID: orderID}); err != nil {
		return false, fmt.Errorf("expire pending payments: %w", err)
	}
	if _, err := q.CancelPendingOrderForTenant(ctx, dbgen.CancelPendingOrderForTenantParams{TenantID: tenantID, ID: orderID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("cancel order: %w", err)
	}
	return true, nil
}
