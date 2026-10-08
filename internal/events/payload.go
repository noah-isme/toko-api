package events

import (
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// Sources and reasons carried by order.canceled payloads.
const (
	OrderCanceledSourceAdmin            = "admin"
	OrderCanceledSourceIntentGuard      = "intent_guard"
	OrderCanceledSourceReservationSweep = "reservation_sweep"

	OrderCanceledReasonReservationExpired = "reservation_expired"
)

// OrderCanceled describes one order.canceled event.
type OrderCanceled struct {
	OrderID pgtype.UUID
	// PaymentID is the payment whose status change cancelled the order; an
	// invalid id is written as "" (the expiry paths cancel without one).
	PaymentID pgtype.UUID
	// Status is the payment status the cancelling path wrote (EXPIRED,
	// FAILED), or the order status for an admin cancellation.
	Status string
	// UserID and Email are omitted from the payload when empty.
	UserID pgtype.UUID
	Email  string
	// Reason and Source are omitted when empty (the payment webhook sets
	// neither).
	Reason string
	Source string
}

// OrderCanceledPayload builds the order.canceled payload. Every emitter uses
// it so consumers see one shape: orderId, paymentId and status are always
// present; userId, email, reason and source only when known.
func OrderCanceledPayload(c OrderCanceled) map[string]any {
	payload := map[string]any{
		"orderId":   uuidString(c.OrderID),
		"paymentId": uuidString(c.PaymentID),
		"status":    c.Status,
	}
	if c.UserID.Valid {
		payload["userId"] = uuidString(c.UserID)
	}
	if c.Email != "" {
		payload["email"] = c.Email
	}
	if c.Reason != "" {
		payload["reason"] = c.Reason
	}
	if c.Source != "" {
		payload["source"] = c.Source
	}
	return payload
}

func uuidString(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}
