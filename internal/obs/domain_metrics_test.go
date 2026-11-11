package obs

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
)

func TestFailOpenCounters(t *testing.T) {
	// Before registration the helpers must be no-ops, not nil dereferences.
	savedLock, savedIdem := LockFailOpenTotal, IdempotencyFailOpenTotal
	LockFailOpenTotal, IdempotencyFailOpenTotal = nil, nil
	IncLockFailOpen(LockScopePaymentIntent)
	IncIdempotencyFailOpen()
	LockFailOpenTotal, IdempotencyFailOpenTotal = savedLock, savedIdem

	reg := prometheus.NewRegistry()
	MustRegisterDomainMetrics("toko", reg)
	if LockFailOpenTotal == nil || IdempotencyFailOpenTotal == nil {
		t.Fatal("fail-open counters not initialised")
	}

	lockBefore := testutil.ToFloat64(LockFailOpenTotal.WithLabelValues(LockScopePaymentIntent))
	idemBefore := testutil.ToFloat64(IdempotencyFailOpenTotal)
	IncLockFailOpen(LockScopePaymentIntent)
	IncIdempotencyFailOpen()
	if got := testutil.ToFloat64(LockFailOpenTotal.WithLabelValues(LockScopePaymentIntent)) - lockBefore; got != 1 {
		t.Fatalf("lock fail-open delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(IdempotencyFailOpenTotal) - idemBefore; got != 1 {
		t.Fatalf("idempotency fail-open delta = %v, want 1", got)
	}

	names := map[string]bool{}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, f := range families {
		names[f.GetName()] = true
	}
	for _, want := range []string{"toko_lock_fail_open_total", "toko_idempotency_fail_open_total"} {
		if !names[want] {
			t.Fatalf("metric %s not registered; got %v", want, names)
		}
	}
}

func TestPaymentRefundNeededPreInitialised(t *testing.T) {
	saved := PaymentRefundNeededTotal
	PaymentRefundNeededTotal = nil
	IncPaymentRefundNeeded("stub", "order_not_payable") // must not panic before registration
	PaymentRefundNeededTotal = saved

	reg := prometheus.NewRegistry()
	MustRegisterDomainMetrics("toko", reg)
	if PaymentRefundNeededTotal == nil {
		t.Fatal("refund-needed counter not initialised")
	}
	// A fresh registry only receives the collectors when this test is the
	// first to register (sync.Once); register explicitly otherwise.
	_ = reg.Register(PaymentRefundNeededTotal)

	if got := testutil.CollectAndCount(PaymentRefundNeededTotal, "toko_payment_refund_needed_total"); got != len(RefundNeededProviders)*len(RefundNeededReasons) {
		t.Fatalf("pre-initialised series = %d, want %d", got, len(RefundNeededProviders)*len(RefundNeededReasons))
	}
	for _, provider := range RefundNeededProviders {
		for _, reason := range RefundNeededReasons {
			if v := testutil.ToFloat64(PaymentRefundNeededTotal.WithLabelValues(provider, reason)); v != 0 {
				t.Fatalf("%s/%s = %v, want 0", provider, reason, v)
			}
		}
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	found := 0
	for _, f := range families {
		if f.GetName() == "toko_payment_refund_needed_total" {
			found = len(f.GetMetric())
		}
	}
	if want := len(RefundNeededProviders) * len(RefundNeededReasons); found != want {
		t.Fatalf("gathered %d toko_payment_refund_needed_total series, want %d", found, want)
	}

	before := testutil.ToFloat64(PaymentRefundNeededTotal.WithLabelValues("stub", "order_not_payable"))
	IncPaymentRefundNeeded("stub", "order_not_payable")
	if v := testutil.ToFloat64(PaymentRefundNeededTotal.WithLabelValues("stub", "order_not_payable")) - before; v != 1 {
		t.Fatalf("increment delta = %v, want 1", v)
	}
}

// The WebhookP99Slow alert (deploy/prometheus/alerts.yml) queries
// toko_webhook_attempt_duration_ms_bucket; pin the exposed series name.
func TestWebhookAttemptLatencySeriesName(t *testing.T) {
	MustRegisterDomainMetrics("toko", prometheus.NewRegistry())
	WebhookAttemptLatency.WithLabelValues("delivered").Observe(12)
	out, err := testutil.CollectAndFormat(WebhookAttemptLatency, expfmt.TypeTextPlain, "toko_webhook_attempt_duration_ms")
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	if !strings.Contains(string(out), `toko_webhook_attempt_duration_ms_bucket{result="delivered",le="25"} `) {
		t.Fatalf("series name drifted from the alert expression:\n%s", out)
	}
}
