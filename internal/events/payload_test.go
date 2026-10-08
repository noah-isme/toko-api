package events_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/noah-isme/backend-toko/internal/events"
)

func TestOrderCanceledPayloadKeys(t *testing.T) {
	orderID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	paymentID := pgtype.UUID{Bytes: uuid.New(), Valid: true}

	cases := []struct {
		name string
		in   events.OrderCanceled
		want map[string]any
	}{
		{
			name: "reservation sweep",
			in: events.OrderCanceled{OrderID: orderID, Status: "EXPIRED", UserID: userID, Email: "a@b.c",
				Reason: events.OrderCanceledReasonReservationExpired, Source: events.OrderCanceledSourceReservationSweep},
			want: map[string]any{"orderId": uuid.UUID(orderID.Bytes).String(), "paymentId": "", "status": "EXPIRED",
				"userId": uuid.UUID(userID.Bytes).String(), "email": "a@b.c", "reason": "reservation_expired", "source": "reservation_sweep"},
		},
		{
			name: "intent guard without user",
			in: events.OrderCanceled{OrderID: orderID, Status: "EXPIRED",
				Reason: events.OrderCanceledReasonReservationExpired, Source: events.OrderCanceledSourceIntentGuard},
			want: map[string]any{"orderId": uuid.UUID(orderID.Bytes).String(), "paymentId": "", "status": "EXPIRED",
				"reason": "reservation_expired", "source": "intent_guard"},
		},
		{
			name: "payment webhook (no reason, no source)",
			in:   events.OrderCanceled{OrderID: orderID, PaymentID: paymentID, Status: "FAILED", UserID: userID},
			want: map[string]any{"orderId": uuid.UUID(orderID.Bytes).String(), "paymentId": uuid.UUID(paymentID.Bytes).String(),
				"status": "FAILED", "userId": uuid.UUID(userID.Bytes).String()},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubStore{}
			bus := &events.Bus{Store: store}
			_, err := bus.Emit(context.Background(), events.TopicOrderCanceled, orderID, events.OrderCanceledPayload(tc.in))
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(store.lastParams.Payload, &got))
			require.Equal(t, tc.want, got)
		})
	}
}
