package order

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/db/txretry"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/reservation"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// AdminOrderStore is the tenant-scoped query surface used by AdminHandler.
// *dbgen.Queries satisfies it.
type AdminOrderStore interface {
	AdminGetOrderStatus(ctx context.Context, arg dbgen.AdminGetOrderStatusParams) (dbgen.OrderStatus, error)
	AdminUpdateOrderStatusIfAllowed(ctx context.Context, arg dbgen.AdminUpdateOrderStatusIfAllowedParams) (pgtype.UUID, error)
}

// AdminHandler provides administrative order management endpoints.
type AdminHandler struct {
	Q AdminOrderStore
	// Pool runs PENDING_PAYMENT -> CANCELLED together with the stock release
	// in one transaction. Nil falls back to the plain status transition (unit
	// tests only).
	Pool *pgxpool.Pool
	// Events receives order.canceled after an admin cancellation commits.
	// Optional: nil skips the event.
	Events EventEmitter
}

// EventEmitter is the slice of *events.Bus the admin handler uses.
type EventEmitter interface {
	Emit(ctx context.Context, topic string, aggregateID pgtype.UUID, payload any) (dbgen.DomainEvent, error)
}

// canceledEventLookup is the optional read surface used to address the
// order.canceled event; *dbgen.Queries satisfies it.
type canceledEventLookup interface {
	GetOrderByTenant(ctx context.Context, arg dbgen.GetOrderByTenantParams) (dbgen.GetOrderByTenantRow, error)
	GetUserByID(ctx context.Context, id pgtype.UUID) (dbgen.GetUserByIDRow, error)
}

var errOrderStatusChanged = errors.New("order status changed concurrently")

type patchStatusRequest struct {
	Status string `json:"status"`
}

// PatchStatus updates the order status with state-machine validation.
func (h *AdminHandler) PatchStatus(w http.ResponseWriter, r *http.Request) {
	if h.Q == nil {
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "order queries not configured", nil)
		return
	}
	orderID := chi.URLParam(r, "id")
	oID, err := parseUUID(orderID)
	if err != nil {
		common.JSONError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid order id", nil)
		return
	}
	var req patchStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		common.JSONError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid payload", nil)
		return
	}
	if req.Status == "" {
		common.JSONError(w, http.StatusBadRequest, "BAD_REQUEST", "status is required", nil)
		return
	}
	target := dbgen.OrderStatus(req.Status)
	if !isAllowedAdminTarget(target) {
		common.JSONError(w, http.StatusBadRequest, "BAD_REQUEST", "unsupported status", nil)
		return
	}
	tenantID, ok := tenantFromRequest(r)
	if !ok {
		common.JSONError(w, http.StatusBadRequest, "MISSING_TENANT", "tenant is required", nil)
		return
	}
	// Both statements filter by tenant: an order of another tenant is
	// indistinguishable from a missing one (404), so ids never leak across tenants.
	current, err := h.Q.AdminGetOrderStatus(r.Context(), dbgen.AdminGetOrderStatusParams{ID: oID, TenantID: tenantID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			common.JSONError(w, http.StatusNotFound, "NOT_FOUND", "order not found", nil)
			return
		}
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to load order", nil)
		return
	}
	if !isAllowedTransition(current, target) {
		common.JSONError(w, http.StatusConflict, "INVALID_STATE", "cannot transition to equal or previous state", nil)
		return
	}
	if target == dbgen.OrderStatusCANCELLED && current == dbgen.OrderStatusPENDINGPAYMENT && h.Pool != nil {
		// Cancelling an unpaid order also gives back its reserved stock and
		// flash-sale quota and expires its pending payments, in one transaction.
		if err := h.cancelPending(r.Context(), tenantID, oID); err != nil {
			switch {
			case errors.Is(err, errOrderStatusChanged):
				common.JSONError(w, http.StatusConflict, "ORDER_STATUS_CHANGED", "order status changed concurrently; reload and retry", nil)
			case errors.Is(err, errOrderNotFound):
				common.JSONError(w, http.StatusNotFound, "NOT_FOUND", "order not found", nil)
			default:
				common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to cancel order", nil)
			}
			return
		}
	} else if _, err := h.Q.AdminUpdateOrderStatusIfAllowed(r.Context(), dbgen.AdminUpdateOrderStatusIfAllowedParams{ID: oID, TenantID: tenantID, Status: target}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			common.JSONError(w, http.StatusConflict, "INVALID_STATE", "state transition not allowed", nil)
			return
		}
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to update order status", nil)
		return
	}
	if target == dbgen.OrderStatusCANCELLED {
		// PAID -> CANCELLED only announces the cancellation: committed stock is
		// not restocked and refunds stay manual.
		h.emitCanceled(r.Context(), tenantID, oID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// cancelPending cancels a PENDING_PAYMENT order of tenantID and releases what
// it holds, following the global lock order (internal/reservation): the order
// row first, then its payments, then its reservations and stock. A pending
// payment is expired (with a payment event) so it is no longer reused. It
// returns errOrderStatusChanged when the order left PENDING_PAYMENT before its
// row was locked, and errOrderNotFound when it is not this tenant's order.
func (h *AdminHandler) cancelPending(ctx context.Context, tenantID, orderID pgtype.UUID) error {
	return txretry.Run(ctx, txretry.DefaultAttempts, func(ctx context.Context) error {
		tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		qtx := dbgen.New(tx)
		ord, err := qtx.GetOrderByIDForUpdate(ctx, orderID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errOrderNotFound
			}
			return fmt.Errorf("lock order: %w", err)
		}
		if !cart.UUIDEqual(ord.TenantID, tenantID) {
			return errOrderNotFound
		}
		if ord.Status != dbgen.OrderStatusPENDINGPAYMENT {
			return errOrderStatusChanged
		}
		paymentIDs, err := qtx.ExpirePendingPaymentsByOrder(ctx, orderID)
		if err != nil {
			return fmt.Errorf("expire payments: %w", err)
		}
		eventPayload, _ := json.Marshal(map[string]any{"source": "admin", "reason": "order_cancelled"})
		for _, pid := range paymentIDs {
			if err := qtx.InsertPaymentEvent(ctx, dbgen.InsertPaymentEventParams{PaymentID: pid, Status: dbgen.PaymentStatusEXPIRED, Payload: eventPayload}); err != nil {
				return fmt.Errorf("insert payment event: %w", err)
			}
		}
		if _, err := qtx.AdminUpdateOrderStatusIfAllowed(ctx, dbgen.AdminUpdateOrderStatusIfAllowedParams{ID: orderID, TenantID: tenantID, Status: dbgen.OrderStatusCANCELLED}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errOrderStatusChanged
			}
			return fmt.Errorf("cancel order: %w", err)
		}
		if _, err := reservation.ReleaseOrder(ctx, qtx, orderID, dbgen.InventoryReservationStatusRELEASED); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
}

// emitCanceled announces order.canceled (source admin) after the cancellation
// is durable. The user and email are added when the store can look them up.
func (h *AdminHandler) emitCanceled(ctx context.Context, tenantID, orderID pgtype.UUID) {
	if h.Events == nil {
		return
	}
	payload := map[string]any{
		"orderId":  cart.UUIDString(orderID),
		"tenantId": cart.UUIDString(tenantID),
		"status":   string(dbgen.OrderStatusCANCELLED),
		"source":   "admin",
	}
	if lookup, ok := h.Q.(canceledEventLookup); ok {
		if ord, err := lookup.GetOrderByTenant(ctx, dbgen.GetOrderByTenantParams{TenantID: tenantID, ID: orderID}); err == nil && ord.UserID.Valid {
			payload["userId"] = cart.UUIDString(ord.UserID)
			if user, err := lookup.GetUserByID(ctx, ord.UserID); err == nil && user.Email != "" {
				payload["email"] = user.Email
			}
		}
	}
	_, _ = h.Events.Emit(ctx, events.TopicOrderCanceled, orderID, payload)
}

// isAllowedAdminTarget lists the statuses an admin may set with PATCH status.
// EXPIRED is system-only (checkout-expiry job or a provider-reported expiry)
// and terminal, so it is neither a target here nor a source in
// allowedOrderTransitions. PAID is reached through the payment webhook or
// POST /admin/orders/{id}/confirm-payment, which also settle stock.
func isAllowedAdminTarget(status dbgen.OrderStatus) bool {
	switch status {
	case dbgen.OrderStatusPACKED, dbgen.OrderStatusSHIPPED, dbgen.OrderStatusOUTFORDELIVERY, dbgen.OrderStatusDELIVERED, dbgen.OrderStatusCANCELLED:
		return true
	}
	return false
}

// isAllowedTransition mirrors the guard in the UpdateOrderStatusIfAllowed query.
// The SQL remains the race-safe source of truth; this pre-check exists only so a
// rejected transition returns 409 with a clear reason instead of pgx.ErrNoRows.
// Cancellation moves backwards in the fulfilment order, so a monotonic rank
// comparison cannot express it.
func isAllowedTransition(current, target dbgen.OrderStatus) bool {
	allowed, ok := allowedOrderTransitions[current]
	if !ok {
		return false
	}
	for _, candidate := range allowed {
		if candidate == target {
			return true
		}
	}
	return false
}

var allowedOrderTransitions = map[dbgen.OrderStatus][]dbgen.OrderStatus{
	dbgen.OrderStatusPENDINGPAYMENT: {dbgen.OrderStatusPAID, dbgen.OrderStatusCANCELLED},
	dbgen.OrderStatusPAID:           {dbgen.OrderStatusPACKED, dbgen.OrderStatusCANCELLED},
	dbgen.OrderStatusPACKED:         {dbgen.OrderStatusSHIPPED},
	dbgen.OrderStatusSHIPPED:        {dbgen.OrderStatusOUTFORDELIVERY},
	dbgen.OrderStatusOUTFORDELIVERY: {dbgen.OrderStatusDELIVERED},
}

// tenantFromRequest resolves the tenant set by the tenant resolver middleware.
func tenantFromRequest(r *http.Request) (pgtype.UUID, bool) {
	raw, ok := tenant.FromContext(r.Context())
	if !ok {
		return pgtype.UUID{}, false
	}
	id, err := parseUUID(raw)
	if err != nil {
		return pgtype.UUID{}, false
	}
	return id, true
}

func parseUUID(value string) (pgtype.UUID, error) {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return pgtype.UUID{}, err
	}
	return pgtype.UUID{Bytes: parsed, Valid: true}, nil
}
