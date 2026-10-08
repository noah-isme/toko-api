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
	"github.com/noah-isme/backend-toko/internal/checkout"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// AdminHandler provides administrative order management endpoints.
type AdminHandler struct {
	Q *dbgen.Queries
	// Pool runs the PENDING_PAYMENT -> CANCELLED release in one transaction.
	Pool *pgxpool.Pool
	// Events receives order.canceled after an admin cancellation commits.
	// Optional: nil skips the event.
	Events EventEmitter
}

// EventEmitter is the slice of *events.Bus the admin handler uses.
type EventEmitter interface {
	Emit(ctx context.Context, topic string, aggregateID pgtype.UUID, payload any) (dbgen.DomainEvent, error)
}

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
	ctx := r.Context()
	// Tenant guard: an order of another tenant is reported as not found, and
	// nothing is written for it.
	tenantID, ok := tenantFromContext(ctx)
	if !ok {
		common.JSONError(w, http.StatusNotFound, "NOT_FOUND", "order not found", nil)
		return
	}
	ord, err := h.Q.GetOrderByID(ctx, oID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			common.JSONError(w, http.StatusNotFound, "NOT_FOUND", "order not found", nil)
			return
		}
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to load order", nil)
		return
	}
	if !ord.TenantID.Valid || ord.TenantID.Bytes != tenantID.Bytes {
		common.JSONError(w, http.StatusNotFound, "NOT_FOUND", "order not found", nil)
		return
	}
	if !isAllowedTransition(ord.Status, target) {
		common.JSONError(w, http.StatusConflict, "INVALID_STATE", "cannot transition to equal or previous state", nil)
		return
	}
	if target == dbgen.OrderStatusCANCELLED && ord.Status == dbgen.OrderStatusPENDINGPAYMENT {
		// Cancelling an unpaid order also gives back its reserved stock and
		// flash-sale quota and expires its pending payments, in one transaction.
		if h.Pool == nil {
			common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "order transactions not configured", nil)
			return
		}
		cancelled, err := h.cancelPending(ctx, tenantID, oID)
		if err != nil {
			common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to cancel order", nil)
			return
		}
		if !cancelled {
			common.JSONError(w, http.StatusConflict, "ORDER_STATUS_CHANGED", "order status changed concurrently; reload and retry", nil)
			return
		}
	} else if _, err := h.Q.UpdateOrderStatusIfAllowed(ctx, dbgen.UpdateOrderStatusIfAllowedParams{ID: oID, Status: target}); err != nil {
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
		h.emitCanceled(ctx, ord)
	}
	w.WriteHeader(http.StatusNoContent)
}

// cancelPending runs checkout.CancelPendingOrder in its own transaction and
// commits only when the order was actually cancelled.
func (h *AdminHandler) cancelPending(ctx context.Context, tenantID, orderID pgtype.UUID) (bool, error) {
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cancelled, err := checkout.CancelPendingOrder(ctx, h.Q.WithTx(tx), tenantID, orderID)
	if err != nil || !cancelled {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// emitCanceled announces order.canceled after the cancellation is durable.
// The payload is events.OrderCanceledPayload with source admin (paymentId
// is empty: an admin cancellation is not tied to one payment).
func (h *AdminHandler) emitCanceled(ctx context.Context, ord dbgen.Order) {
	if h.Events == nil {
		return
	}
	ev := events.OrderCanceled{
		OrderID: ord.ID,
		Status:  string(dbgen.OrderStatusCANCELLED),
		UserID:  ord.UserID,
		Source:  events.OrderCanceledSourceAdmin,
	}
	if ord.UserID.Valid {
		if user, err := h.Q.GetUserByID(ctx, ord.UserID); err == nil {
			ev.Email = user.Email
		}
	}
	_, _ = h.Events.Emit(ctx, events.TopicOrderCanceled, ord.ID, events.OrderCanceledPayload(ev))
}

func tenantFromContext(ctx context.Context) (pgtype.UUID, bool) {
	raw, ok := tenant.FromContext(ctx)
	if !ok {
		return pgtype.UUID{}, false
	}
	id, err := cart.ToUUID(raw)
	if err != nil {
		return pgtype.UUID{}, false
	}
	return id, true
}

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

func parseUUID(value string) (pgtype.UUID, error) {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return pgtype.UUID{}, err
	}
	return pgtype.UUID{Bytes: parsed, Valid: true}, nil
}
