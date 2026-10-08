package checkout

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/cart"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
)

// canceledEventTimeout bounds the post-commit order.canceled emits of one
// sweep. It runs on a context detached from the caller's (a customer request
// or a sweep deadline), so a cancelled caller never drops the events.
const canceledEventTimeout = 10 * time.Second

// canceledEventQueries is what announcing an expiry cancellation needs: the
// order's user (tenant-scoped) and that user's email.
type canceledEventQueries interface {
	GetOrderByTenant(ctx context.Context, arg dbgen.GetOrderByTenantParams) (dbgen.GetOrderByTenantRow, error)
	GetUserByID(ctx context.Context, id pgtype.UUID) (dbgen.GetUserByIDRow, error)
}

// emitExpiredCancellations emits order.canceled for every order an expiry
// sweep cancelled. Call it only after the cancelling transaction committed.
// Failures are logged; they never undo the cancellation.
func emitExpiredCancellations(ctx context.Context, bus *events.Bus, q canceledEventQueries, logger *zerolog.Logger, tenantID pgtype.UUID, orderIDs []pgtype.UUID, source string) {
	if bus == nil {
		return
	}
	for _, orderID := range orderIDs {
		ev := events.OrderCanceled{
			OrderID: orderID,
			Status:  string(dbgen.PaymentStatusEXPIRED),
			Reason:  events.OrderCanceledReasonReservationExpired,
			Source:  source,
		}
		if q != nil {
			if ord, err := q.GetOrderByTenant(ctx, dbgen.GetOrderByTenantParams{TenantID: tenantID, ID: orderID}); err == nil && ord.UserID.Valid {
				ev.UserID = ord.UserID
				if user, err := q.GetUserByID(ctx, ord.UserID); err == nil {
					ev.Email = user.Email
				}
			}
		}
		if _, err := bus.Emit(ctx, events.TopicOrderCanceled, orderID, events.OrderCanceledPayload(ev)); err != nil && logger != nil {
			logger.Warn().Err(err).Str("orderId", cart.UUIDString(orderID)).Str("source", source).Msg("emit order.canceled failed")
		}
	}
}

// emitExpiredCancellationsAsync runs emitExpiredCancellations in a detached
// goroutine with its own deadline, so the customer's checkout request never
// waits for N emits.
func (s *Service) emitExpiredCancellationsAsync(ctx context.Context, tenantID pgtype.UUID, orderIDs []pgtype.UUID) {
	if s.Events == nil || len(orderIDs) == 0 {
		return
	}
	detached := context.WithoutCancel(ctx)
	go func() {
		ectx, cancel := context.WithTimeout(detached, canceledEventTimeout)
		defer cancel()
		emitExpiredCancellations(ectx, s.Events, s.Q, s.Logger, tenantID, orderIDs, events.OrderCanceledSourceReservationSweep)
	}()
}
