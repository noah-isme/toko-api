package checkout

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgtype"
	redis "github.com/redis/go-redis/v9"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/lock"
)

func newTestLocker(t *testing.T) (*lock.Locker, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return &lock.Locker{R: client}, mr
}

func TestSweeperRunDisabled(t *testing.T) {
	var calls atomic.Int32
	s := &Sweeper{Interval: 0, sweepOnce: func(context.Context) error { calls.Add(1); return nil }}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run with Interval 0 did not return immediately")
	}
	if calls.Load() != 0 {
		t.Fatalf("SweepOnce called %d times, want 0", calls.Load())
	}
}

func TestSweeperRunStopsOnCancel(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	s := &Sweeper{Interval: 10 * time.Millisecond, sweepOnce: func(context.Context) error {
		if calls.Add(1) == 3 {
			cancel()
		}
		return nil
	}}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after ctx was cancelled")
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("SweepOnce called %d times, want 3", n)
	}
}

func TestSweeperSkipsTenantWhenLockHeld(t *testing.T) {
	locker, mr := newTestLocker(t)
	tenantID := newPgUUID()
	if err := mr.Set(sweepLockKeyPrefix+cart.UUIDString(tenantID), "other-replica"); err != nil {
		t.Fatal(err)
	}
	var batches int
	s := &Sweeper{
		Locker:  locker,
		Tenants: func(context.Context) ([]pgtype.UUID, error) { return []pgtype.UUID{tenantID}, nil },
		sweepBatch: func(context.Context, pgtype.UUID, pgtype.UUID) (sweepPage, error) {
			batches++
			return sweepPage{}, nil
		},
	}
	if err := s.SweepOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if batches != 0 {
		t.Fatalf("batches = %d, want 0 (lock held by another replica)", batches)
	}
	if v, _ := mr.Get(sweepLockKeyPrefix + cart.UUIDString(tenantID)); v != "other-replica" {
		t.Fatalf("foreign lock was touched: %q", v)
	}
}

func TestSweeperReleasesLockAfterSweep(t *testing.T) {
	locker, mr := newTestLocker(t)
	tenantID := newPgUUID()
	s := &Sweeper{
		Locker: locker,
		sweepBatch: func(context.Context, pgtype.UUID, pgtype.UUID) (sweepPage, error) {
			if !mr.Exists(sweepLockKeyPrefix + cart.UUIDString(tenantID)) {
				t.Error("batch ran without the tenant lock")
			}
			return sweepPage{}, nil
		},
	}
	if err := s.SweepTenant(context.Background(), tenantID); err != nil {
		t.Fatal(err)
	}
	if mr.Exists(sweepLockKeyPrefix + cart.UUIDString(tenantID)) {
		t.Fatal("tenant lock not released")
	}
}

// Paging continues while batches are full and advance, and stops on a batch
// whose LastID did not move (no progress), even though it was full.
func TestSweeperPagingStopsWithoutProgress(t *testing.T) {
	locker, _ := newTestLocker(t)
	stuck := newPgUUID()
	var afterIDs []pgtype.UUID
	s := &Sweeper{
		Locker: locker,
		Batch:  2,
		sweepBatch: func(_ context.Context, _ pgtype.UUID, afterID pgtype.UUID) (sweepPage, error) {
			afterIDs = append(afterIDs, afterID)
			return sweepPage{Listed: 2, LastID: stuck}, nil
		},
	}
	if err := s.SweepTenant(context.Background(), newPgUUID()); err != nil {
		t.Fatal(err)
	}
	if len(afterIDs) != 2 || afterIDs[0].Valid || afterIDs[1] != stuck {
		t.Fatalf("batches called with %v, want [zero, stuck] then stop", afterIDs)
	}
}

func TestSweeperPagingStopsOnShortBatch(t *testing.T) {
	locker, _ := newTestLocker(t)
	var calls int
	s := &Sweeper{
		Locker: locker,
		Batch:  2,
		sweepBatch: func(context.Context, pgtype.UUID, pgtype.UUID) (sweepPage, error) {
			calls++
			if calls == 1 {
				return sweepPage{Listed: 2, LastID: newPgUUID()}, nil
			}
			return sweepPage{Listed: 1, LastID: newPgUUID()}, nil
		},
	}
	if err := s.SweepTenant(context.Background(), newPgUUID()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("batches = %d, want 2", calls)
	}
}

// Events for a committed batch are emitted on a live context even when the
// sweep deadline has already expired by then.
func TestSweeperEmitsAfterSweepDeadline(t *testing.T) {
	locker, _ := newTestLocker(t)
	tenantID, orderID := newPgUUID(), newPgUUID()
	var mu sync.Mutex
	var emitted []pgtype.UUID
	s := &Sweeper{
		Locker:       locker,
		SweepTimeout: 20 * time.Millisecond,
		Tenants:      func(context.Context) ([]pgtype.UUID, error) { return []pgtype.UUID{tenantID}, nil },
		sweepBatch: func(ctx context.Context, _ pgtype.UUID, _ pgtype.UUID) (sweepPage, error) {
			<-ctx.Done() // the batch committed just as the sweep deadline passed
			return sweepPage{Listed: 1, Cancelled: []pgtype.UUID{orderID}}, nil
		},
		emit: func(ctx context.Context, gotTenant pgtype.UUID, ids []pgtype.UUID) {
			if ctx.Err() != nil {
				t.Errorf("emit ctx is done: %v", ctx.Err())
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Error("emit ctx has no deadline of its own")
			}
			if gotTenant != tenantID {
				t.Errorf("emit tenant = %v, want %v", gotTenant, tenantID)
			}
			mu.Lock()
			emitted = append(emitted, ids...)
			mu.Unlock()
		},
	}
	if err := s.SweepOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(emitted) != 1 || emitted[0] != orderID {
		t.Fatalf("emitted = %v, want [%v]", emitted, orderID)
	}
}

func TestSweeperRedisErrorSkipsTenant(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { _ = client.Close() })
	var batches int
	s := &Sweeper{
		Locker: &lock.Locker{R: client},
		sweepBatch: func(context.Context, pgtype.UUID, pgtype.UUID) (sweepPage, error) {
			batches++
			return sweepPage{}, nil
		},
	}
	if err := s.SweepTenant(context.Background(), newPgUUID()); err != nil {
		t.Fatalf("SweepTenant = %v, want nil (skip the tick)", err)
	}
	if batches != 0 {
		t.Fatalf("batches = %d, want 0", batches)
	}
}
