package payment

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/voucher"
)

// recordingSettler wraps the real voucher service and records the queries it
// was handed, so tests can assert settlement ran on the transaction.
type recordingSettler struct {
	inner *voucher.Service
	qs    []voucher.SettleQueries
}

func (r *recordingSettler) SettleTx(ctx context.Context, q voucher.SettleQueries, code string, orderID, userID pgtype.UUID, amount int64) error {
	r.qs = append(r.qs, q)
	return r.inner.SettleTx(ctx, q, code, orderID, userID, amount)
}

// withVoucher gives the fixture's order an applied voucher with a matching
// voucher row and wires a recording settler into the handler.
func (f *webhookFixture) withVoucher() *recordingSettler {
	f.db.order.AppliedVoucherCode = pgtype.Text{String: "PROMO10", Valid: true}
	f.db.order.PricingDiscount = 10000
	f.db.voucher = &dbgen.Voucher{ID: pgUUID(), Code: "PROMO10", Kind: dbgen.DiscountKindFixedAmount, Value: 10000}
	settler := &recordingSettler{inner: &voucher.Service{}}
	f.h.Voucher = settler
	return settler
}

func assertSettledOnTx(t *testing.T, f *webhookFixture, settler *recordingSettler) {
	t.Helper()
	for _, q := range settler.qs {
		stub, ok := q.(stubWebhookQueries)
		if !ok || stub.db != f.db {
			t.Fatalf("SettleTx got queries %T, want the transaction's stubWebhookQueries", q)
		}
	}
}

func TestWebhookPaidSettlesVoucherInTransaction(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	settler := f.withVoucher()
	rec := f.deliver(t, f.h, `{"voucher":1}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(settler.qs) != 1 {
		t.Fatalf("SettleTx calls = %d, want 1", len(settler.qs))
	}
	assertSettledOnTx(t, f, settler)
	if len(f.db.voucherUsages) != 1 || f.db.voucher.UsedCount != 1 {
		t.Fatalf("usages=%d used_count=%d, want 1/1", len(f.db.voucherUsages), f.db.voucher.UsedCount)
	}
	if u := f.db.voucherUsages[0]; u.OrderID != f.db.order.ID || u.UserID != f.db.order.UserID || u.Amount != 10000 {
		t.Fatalf("usage = %+v", u)
	}
	if f.db.commits != 1 {
		t.Fatalf("commits = %d, want 1", f.db.commits)
	}
	// The voucher row is locked last: after the order row.
	calls := strings.Join(f.db.calls, ",")
	if !strings.HasSuffix(calls, "update_order,lock_voucher") {
		t.Fatalf("statement order = %s, want the voucher locked after the order", calls)
	}
	assertLockOrder(t, f.db.calls)
}

// A PAID delivery for an order that cannot be settled (refund needed) must not
// settle the voucher at all.
func TestWebhookRefundNeededDoesNotSettleVoucher(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	settler := f.withVoucher()
	f.db.order.Status = dbgen.OrderStatusCANCELLED
	rec := f.deliver(t, f.h, `{"voucher":2}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.events.count(events.TopicPaymentRefundNeeded) != 1 {
		t.Fatalf("events = %v, want payment.refund_needed", f.events.topics)
	}
	if len(settler.qs) != 0 {
		t.Fatalf("SettleTx called %d times on the refund-needed path, want 0", len(settler.qs))
	}
	if len(f.db.voucherUsages) != 0 || f.db.voucher.UsedCount != 0 {
		t.Fatalf("usages=%d used_count=%d, want none", len(f.db.voucherUsages), f.db.voucher.UsedCount)
	}
}

// A failing used_count increment fails the settlement: 500, no commit, and the
// replay key is released so the provider retries.
func TestWebhookVoucherUsedCountFailureRollsBack(t *testing.T) {
	f := newWebhookFixture(t, "PAID")
	settler := f.withVoucher()
	f.db.voucherIncreaseErr = errors.New("used_count update failed")
	body := `{"voucher":3}`
	rec := f.deliver(t, f.h, body)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "VOUCHER_SETTLEMENT_FAILED") {
		t.Fatalf("status = %d body=%s, want 500 VOUCHER_SETTLEMENT_FAILED", rec.Code, rec.Body.String())
	}
	if len(settler.qs) != 1 {
		t.Fatalf("SettleTx calls = %d, want 1", len(settler.qs))
	}
	assertSettledOnTx(t, f, settler)
	if f.db.commits != 0 || f.db.rollbacks == 0 {
		t.Fatalf("commits=%d rollbacks=%d, want the transaction rolled back", f.db.commits, f.db.rollbacks)
	}
	if f.events.count(events.TopicOrderPaid) != 0 {
		t.Fatalf("events = %v, want no order.paid", f.events.topics)
	}
	if f.redis.Exists(replayKey(body)) {
		t.Fatal("replay key must be released after a 500")
	}
}
