package checkout

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/cart"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/lock"
)

const (
	defaultSweepBatch   = 200
	defaultSweepLockTTL = 45 * time.Second
	sweepLockKeyPrefix  = "lock:reservation-sweep:"
)

// Sweeper periodically expires lapsed stock reservations and cancels their
// unpaid orders, so stock comes back without waiting for the next checkout of
// the same tenant. It runs in the worker. Only active tenants are swept. Each
// tenant is guarded by a Redis try-lock: when several worker replicas tick at
// once, one sweeps the tenant and the others skip it for that tick.
type Sweeper struct {
	Pool   *pgxpool.Pool
	Q      *dbgen.Queries
	Locker *lock.Locker
	// LockTTL is the per-tenant lock's expiry; <= 0 means 45 s.
	LockTTL time.Duration
	// Interval between sweeps; <= 0 disables the sweeper.
	Interval time.Duration
	// SweepTimeout bounds one SweepOnce; <= 0 means Interval.
	SweepTimeout time.Duration
	// Batch caps the reservations handled per transaction; <= 0 means 200.
	Batch int
	// Tenants lists the tenants to sweep; nil means Q.ListActiveTenantIDs.
	Tenants func(ctx context.Context) ([]pgtype.UUID, error)
	// Events receives order.canceled (source reservation_sweep) after each
	// batch commits. Nil skips the events.
	Events *events.Bus
	Logger *zerolog.Logger

	// Test seams; nil means the real implementation.
	sweepOnce  func(ctx context.Context) error
	sweepBatch func(ctx context.Context, tenantID, afterID pgtype.UUID) (sweepPage, error)
	emit       func(ctx context.Context, tenantID pgtype.UUID, orderIDs []pgtype.UUID)
}

// Run sweeps after a random first-tick jitter in [0, Interval/2] and then
// every Interval until ctx is done. It returns nil at once when Interval <= 0.
func (s *Sweeper) Run(ctx context.Context) error {
	if s.Interval <= 0 {
		return nil
	}
	jitter := time.Duration(rand.Int64N(int64(s.Interval/2) + 1))
	timer := time.NewTimer(jitter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-timer.C:
	}
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	for {
		once := s.SweepOnce
		if s.sweepOnce != nil {
			once = s.sweepOnce
		}
		if err := once(ctx); err != nil && ctx.Err() == nil {
			s.warn(err, "reservation sweep failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// SweepOnce sweeps every tenant once under a deadline of SweepTimeout. A
// tenant's failure is logged and the next tenant is still swept; the joined
// errors are returned.
func (s *Sweeper) SweepOnce(ctx context.Context) error {
	timeout := s.SweepTimeout
	if timeout <= 0 {
		timeout = s.Interval
	}
	if timeout <= 0 {
		timeout = time.Minute
	}
	sweepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	list := s.Tenants
	if list == nil {
		if s.Q == nil {
			return errors.New("reservation sweep: queries not configured")
		}
		list = s.Q.ListActiveTenantIDs
	}
	tenants, err := list(sweepCtx)
	if err != nil {
		return fmt.Errorf("reservation sweep: list tenants: %w", err)
	}
	var joined error
	for _, tenantID := range tenants {
		if sweepCtx.Err() != nil {
			break
		}
		if err := s.SweepTenant(sweepCtx, tenantID); err != nil {
			s.warnTenant(err, tenantID, "reservation sweep: tenant failed")
			joined = errors.Join(joined, err)
		}
	}
	return joined
}

// SweepTenant sweeps one tenant in batches of Batch reservations, each in its
// own transaction, while holding the tenant's try-lock. A lock already held
// (another replica) or a Redis error skips the tenant for this tick. Paging
// stops on a short batch, on a batch that did not advance, or when ctx is
// done. order.canceled is emitted after each commit on a context detached
// from ctx, so an expiring sweep deadline never drops events.
func (s *Sweeper) SweepTenant(ctx context.Context, tenantID pgtype.UUID) error {
	if s.Locker == nil {
		return errors.New("reservation sweep: locker not configured")
	}
	ttl := s.LockTTL
	if ttl <= 0 {
		ttl = defaultSweepLockTTL
	}
	release, acquired, err := s.Locker.TryLock(ctx, sweepLockKeyPrefix+cart.UUIDString(tenantID), ttl)
	if err != nil {
		s.warnTenant(err, tenantID, "reservation sweep: lock unavailable; tenant skipped this tick")
		return nil
	}
	if !acquired {
		if s.Logger != nil {
			s.Logger.Debug().Str("tenantId", cart.UUIDString(tenantID)).Msg("reservation sweep: held by another replica")
		}
		return nil
	}
	defer release()

	batch := s.batchSize()
	afterID := pgtype.UUID{}
	for {
		page, err := s.runBatch(ctx, tenantID, afterID)
		if err != nil {
			return err
		}
		if len(page.Cancelled) > 0 {
			s.emitCancelled(ctx, tenantID, page.Cancelled)
		}
		if page.Listed < batch || page.LastID == afterID || ctx.Err() != nil {
			return nil
		}
		afterID = page.LastID
	}
}

func (s *Sweeper) batchSize() int {
	if s.Batch <= 0 {
		return defaultSweepBatch
	}
	return s.Batch
}

func (s *Sweeper) runBatch(ctx context.Context, tenantID, afterID pgtype.UUID) (sweepPage, error) {
	if s.sweepBatch != nil {
		return s.sweepBatch(ctx, tenantID, afterID)
	}
	return s.sweepBatchTx(ctx, tenantID, afterID)
}

// sweepBatchTx runs one batch in its own transaction.
func (s *Sweeper) sweepBatchTx(ctx context.Context, tenantID, afterID pgtype.UUID) (sweepPage, error) {
	if s.Pool == nil || s.Q == nil {
		return sweepPage{}, errors.New("reservation sweep: database not configured")
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return sweepPage{}, fmt.Errorf("reservation sweep: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	page, err := sweepExpiredReservations(ctx, newTxSweepQueries(s.Q, tx), s.Logger, tenantID, afterID, s.batchSize())
	if err != nil {
		return sweepPage{}, fmt.Errorf("reservation sweep: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return sweepPage{}, fmt.Errorf("reservation sweep: commit: %w", err)
	}
	return page, nil
}

// emitCancelled announces the committed cancellations on a fresh context
// (never the sweep deadline) bounded by canceledEventTimeout.
func (s *Sweeper) emitCancelled(ctx context.Context, tenantID pgtype.UUID, orderIDs []pgtype.UUID) {
	eventCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), canceledEventTimeout)
	defer cancel()
	if s.emit != nil {
		s.emit(eventCtx, tenantID, orderIDs)
		return
	}
	if s.Events == nil {
		return
	}
	var q canceledEventQueries
	if s.Q != nil {
		q = s.Q
	}
	emitExpiredCancellations(eventCtx, s.Events, q, s.Logger, tenantID, orderIDs, events.OrderCanceledSourceReservationSweep)
}

func (s *Sweeper) warn(err error, msg string) {
	if s.Logger != nil {
		s.Logger.Warn().Err(err).Msg(msg)
	}
}

func (s *Sweeper) warnTenant(err error, tenantID pgtype.UUID, msg string) {
	if s.Logger != nil {
		s.Logger.Warn().Err(err).Str("tenantId", cart.UUIDString(tenantID)).Msg(msg)
	}
}
