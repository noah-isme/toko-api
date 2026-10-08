package obs

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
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
