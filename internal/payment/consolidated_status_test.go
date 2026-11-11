package payment

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5/pgtype"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/obs"
)

type statusStubQueries struct {
	payment    dbgen.Payment
	paymentErr error
	order      dbgen.Order
}

func (q statusStubQueries) GetLatestPaymentByOrder(context.Context, pgtype.UUID) (dbgen.Payment, error) {
	return q.payment, q.paymentErr
}

func (q statusStubQueries) GetOrderByID(context.Context, pgtype.UUID) (dbgen.Order, error) {
	return q.order, nil
}

func TestConsolidatedStatusRefundPending(t *testing.T) {
	cases := []struct {
		name    string
		payment dbgen.PaymentStatus
		order   dbgen.OrderStatus
		want    string
	}{
		{"paid payment on cancelled order", dbgen.PaymentStatusPAID, dbgen.OrderStatusCANCELLED, StatusRefundPending},
		{"paid payment on expired order", dbgen.PaymentStatusPAID, dbgen.OrderStatusEXPIRED, StatusRefundPending},
		{"paid payment on pending order", dbgen.PaymentStatusPAID, dbgen.OrderStatusPENDINGPAYMENT, StatusRefundPending},
		{"paid payment on paid order", dbgen.PaymentStatusPAID, dbgen.OrderStatusPAID, "PAID"},
		{"paid payment on shipped order", dbgen.PaymentStatusPAID, dbgen.OrderStatusSHIPPED, "PAID"},
		{"paid payment on delivered order", dbgen.PaymentStatusPAID, dbgen.OrderStatusDELIVERED, "PAID"},
		{"pending payment", dbgen.PaymentStatusPENDING, dbgen.OrderStatusPENDINGPAYMENT, "PENDING"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := statusStubQueries{payment: dbgen.Payment{Status: tc.payment}, order: dbgen.Order{Status: tc.order}}
			got, err := consolidatedStatus(context.Background(), q, pgtype.UUID{Valid: true})
			if err != nil || got != tc.want {
				t.Fatalf("status = %q err=%v, want %q", got, err, tc.want)
			}
		})
	}
}

// The obs package pre-initialises the refund-needed series from its own copy
// of the reason strings; they must match the reason the webhook reports.
func TestRefundNeededReasonsMatchObs(t *testing.T) {
	if len(obs.RefundNeededReasons) != 1 || obs.RefundNeededReasons[0] != refundReasonOrderNotPayable {
		t.Fatalf("obs.RefundNeededReasons = %v, want [%s]", obs.RefundNeededReasons, refundReasonOrderNotPayable)
	}
}

func pgUUID() pgtype.UUID { return pgtype.UUID{Bytes: uuid.New(), Valid: true} }
