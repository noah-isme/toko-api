package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/db/txretry"
	"github.com/noah-isme/backend-toko/internal/lock"
	"github.com/noah-isme/backend-toko/internal/obs"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// ErrOrderNotPayable is returned by CreateIntent when the order is no longer
// PENDING_PAYMENT (expired, cancelled or paid while the intent was created).
var ErrOrderNotPayable = errors.New("order is no longer pending payment")

// Service coordinates payment intents and status retrieval.
type Service struct {
	Q *dbgen.Queries
	// Pool lets CreateIntent store the new payment under the order row lock.
	// Without it (unit tests) the payment is inserted without the lock.
	Pool            *pgxpool.Pool
	Provider        Provider
	IntentTTL       time.Duration
	CallbackBaseURL string
	// Logger is optional; nil disables payment warnings.
	Logger *zerolog.Logger
	// Locker serialises CreateIntent per order. Nil runs without the lock and
	// warns once (unit tests only).
	Locker *lock.Locker
	// LockTTL is the per-order lock's expiry; <= 0 means 45 s.
	LockTTL time.Duration
	// LockAcquireTimeout bounds the wait for the per-order lock; <= 0 means
	// 20 s (provider timeout 15 s + 5 s).
	LockAcquireTimeout time.Duration

	nilLockerWarn sync.Once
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

// defaultIntentLockAcquireTimeout bounds how long CreateIntent waits for the
// per-order lock: the provider HTTP timeout (15 s) plus a 5 s margin.
const defaultIntentLockAcquireTimeout = 20 * time.Second

// defaultIntentLockTTL matches the LOCK_TTL_SEC default.
const defaultIntentLockTTL = 45 * time.Second

// intentLockKey is the Redis key that serialises intent creation per order.
func intentLockKey(tenantUUID, orderUUID pgtype.UUID) string {
	return "lock:payment-intent:" + cart.UUIDString(tenantUUID) + ":" + cart.UUIDString(orderUUID)
}

func errIntentInProgress() *common.AppError {
	return common.NewAppError("INTENT_IN_PROGRESS", "pembayaran untuk pesanan ini sedang diproses; coba lagi beberapa detik lagi", http.StatusConflict, nil)
}

// intentMetrics carries the labels CreateIntent reports once it returns.
type intentMetrics struct {
	provider string
	result   string
}

// CreateIntent creates (or reuses) a payment intent for the provided order.
//
// Everything from the order reload to the payment insert runs under a
// per-order Redis lock so two concurrent calls cannot both create an intent.
// A caller that cannot get the lock within LockAcquireTimeout (another live
// request holds it) receives 409 INTENT_IN_PROGRESS. When the lock store
// itself fails the call proceeds without the lock (fail open: the behaviour
// before the lock existed) and the fail-open counter is incremented.
func (s *Service) CreateIntent(ctx context.Context, orderID string, amount int64, channel string, cbBase string) (dbgen.Payment, error) {
	var zero dbgen.Payment
	if s == nil || s.Q == nil || s.Provider == nil {
		return zero, errors.New("payment service not configured")
	}
	ctx, span := otel.Tracer("payment.Service").Start(ctx, "PaymentService.CreateIntent")
	defer span.End()

	start := time.Now()
	channelLabel := normaliseLabel(channel)
	m := intentMetrics{provider: inferProviderName(s.Provider), result: "error"}
	defer func() {
		span.SetAttributes(
			attribute.String("payment.provider", m.provider),
			attribute.String("payment.channel", channelLabel),
			attribute.Float64("payment.intent.duration_ms", obs.DurationMillis(time.Since(start))),
			attribute.String("payment.intent.result", m.result),
		)
		if obs.PaymentIntentTotal != nil {
			obs.PaymentIntentTotal.WithLabelValues(m.provider, channelLabel, m.result).Inc()
		}
	}()
	if cbBase == "" {
		cbBase = s.CallbackBaseURL
	}
	orderUUID, err := cart.ToUUID(orderID)
	if err != nil {
		return zero, fmt.Errorf("invalid order id: %w", err)
	}
	span.SetAttributes(attribute.String("order.id", orderID))
	// Never trust order.TenantID alone: the caller's tenant must own the order.
	tenantUUID, ok := tenantFromContext(ctx)
	if !ok {
		return zero, common.NewAppError("NOT_FOUND", "order not found", http.StatusNotFound, nil)
	}

	run := func() (dbgen.Payment, error) {
		return s.createIntentLocked(ctx, tenantUUID, orderUUID, orderID, amount, channel, cbBase, span, &m)
	}
	if s.Locker == nil {
		s.nilLockerWarn.Do(func() {
			if s.Logger != nil {
				s.Logger.Warn().Msg("payment: no locker configured; intent creation is not serialised per order")
			}
		})
		return run()
	}

	acquireTimeout := s.LockAcquireTimeout
	if acquireTimeout <= 0 {
		acquireTimeout = defaultIntentLockAcquireTimeout
	}
	lockTTL := s.LockTTL
	if lockTTL <= 0 {
		lockTTL = defaultIntentLockTTL
	}
	release, outcome, lockErr := s.acquireIntentLock(ctx, intentLockKey(tenantUUID, orderUUID), lockTTL, acquireTimeout)
	switch {
	case outcome == lockAcquired:
		defer release()
		// Runs on the request context: the acquisition deadline must not cut
		// the provider call short.
		return run()
	case ctx.Err() != nil:
		// The client went away while waiting for the lock.
		return zero, ctx.Err()
	case outcome == lockHeld:
		// Another live request held the lock for the whole acquisition window.
		m.result = "in_progress"
		return zero, errIntentInProgress()
	default:
		if s.Logger != nil {
			s.Logger.Warn().Err(lockErr).Str("orderId", orderID).
				Msg("payment: intent lock unavailable; creating intent without the per-order lock (fail open)")
		}
		obs.IncLockFailOpen(obs.LockScopePaymentIntent)
		return run()
	}
}

type intentLockOutcome int

const (
	lockUnavailable intentLockOutcome = iota // the lock store failed
	lockAcquired
	lockHeld // another holder kept the lock until the acquisition timeout
)

// intentLockAttemptTimeout bounds one SetNX. go-redis re-dials an unreachable
// server until the context ends, so without a per-attempt bound a Redis outage
// would look like a lock held for the whole acquisition window (409) instead of
// a store failure (fail open).
const intentLockAttemptTimeout = 2 * time.Second

// acquireIntentLock polls Locker.TryAcquire until it gets the lock, the
// acquisition timeout passes while another holder has it (lockHeld), or the
// lock store returns an error (lockUnavailable). It does not use
// Locker.WithLock because that cannot tell "held by someone else" apart from
// "Redis unreachable" once the context deadline is reached.
func (s *Service) acquireIntentLock(ctx context.Context, key string, ttl, timeout time.Duration) (func(), intentLockOutcome, error) {
	acquireCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	backoff := s.Locker.RetryBackoff
	if backoff <= 0 {
		backoff = 50 * time.Millisecond
	}
	held := false
	for {
		attemptCtx, attemptCancel := context.WithTimeout(acquireCtx, intentLockAttemptTimeout)
		release, ok, err := s.Locker.TryAcquire(attemptCtx, key, ttl)
		attemptCancel()
		if err != nil {
			if held && acquireCtx.Err() != nil {
				return nil, lockHeld, nil
			}
			return nil, lockUnavailable, err
		}
		if ok {
			return release, lockAcquired, nil
		}
		held = true
		timer := time.NewTimer(backoff)
		select {
		case <-acquireCtx.Done():
			timer.Stop()
			return nil, lockHeld, nil
		case <-timer.C:
		}
	}
}

// createIntentLocked loads the order, checks tenant, status and amount,
// reuses a live PENDING intent or asks the provider for a new one and stores
// it under the order row lock (storePayment). CreateIntent calls it while holding the per-order
// lock (or without it when the lock store fails).
func (s *Service) createIntentLocked(ctx context.Context, tenantUUID, orderUUID pgtype.UUID, orderID string, amount int64, channel, cbBase string, span trace.Span, m *intentMetrics) (dbgen.Payment, error) {
	var zero dbgen.Payment
	ttl := s.IntentTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	order, err := s.Q.GetOrderByID(ctx, orderUUID)
	if err != nil {
		return zero, err
	}
	if !cart.UUIDEqual(tenantUUID, order.TenantID) {
		return zero, common.NewAppError("NOT_FOUND", "order not found", http.StatusNotFound, nil)
	}
	if order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		return zero, errNotPayable(order.Status)
	}
	expectedAmount := order.PricingTotal
	if amount > 0 && amount != expectedAmount {
		return zero, fmt.Errorf("amount mismatch: got %d expected %d", amount, expectedAmount)
	}
	existing, err := s.Q.GetLatestPaymentByOrder(ctx, orderUUID)
	if err == nil {
		if existing.Status == dbgen.PaymentStatusPAID {
			return zero, errors.New("order already paid")
		}
		if existing.Status == dbgen.PaymentStatusPENDING {
			if !existing.ExpiresAt.Valid || existing.ExpiresAt.Time.After(time.Now()) {
				if existing.Provider.Valid {
					m.provider = normaliseLabel(existing.Provider.String)
				}
				m.result = "reused"
				return dbgen.Payment{
					ID:              existing.ID,
					OrderID:         existing.OrderID,
					Provider:        existing.Provider,
					Status:          existing.Status,
					ProviderPayload: existing.ProviderPayload,
					CreatedAt:       existing.CreatedAt,
					UpdatedAt:       existing.UpdatedAt,
					Channel:         existing.Channel,
					IntentToken:     existing.IntentToken,
					RedirectUrl:     existing.RedirectUrl,
					Amount:          existing.Amount,
					ExpiresAt:       existing.ExpiresAt,
					TenantID:        existing.TenantID,
				}, nil
			}
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return zero, err
	}

	req := IntentRequest{
		OrderID:         orderID,
		Amount:          expectedAmount,
		Channel:         channel,
		ExpiresAtSec:    int(ttl.Seconds()),
		CallbackBaseURL: cbBase,
	}
	resp, err := s.Provider.CreateIntent(ctx, req)
	if err != nil {
		span.RecordError(err)
		return zero, err
	}
	providerName := resp.Provider
	if providerName == "" {
		providerName = inferProviderName(s.Provider)
	}
	providerName = normaliseLabel(providerName)
	m.provider = providerName
	m.result = "success"
	payload := toJSON(map[string]any{
		"request":  req,
		"response": resp,
	})
	expiresAt := pgtype.Timestamptz{}
	if resp.ExpiresAt > 0 {
		expiresAt.Valid = true
		expiresAt.Time = time.Unix(resp.ExpiresAt, 0)
	} else {
		expiresAt.Valid = true
		expiresAt.Time = time.Now().Add(ttl)
	}
	params := dbgen.CreatePaymentParams{
		OrderID:         orderUUID,
		Provider:        pgtype.Text{String: providerName, Valid: providerName != ""},
		Channel:         pgtype.Text{String: channel, Valid: strings.TrimSpace(channel) != ""},
		Status:          dbgen.PaymentStatusPENDING,
		ProviderPayload: payload,
		IntentToken:     pgtype.Text{String: resp.Token, Valid: strings.TrimSpace(resp.Token) != ""},
		RedirectUrl:     pgtype.Text{String: resp.RedirectURL, Valid: strings.TrimSpace(resp.RedirectURL) != ""},
		Amount:          pgtype.Int8{Int64: expectedAmount, Valid: true},
		ExpiresAt:       expiresAt,
		TenantID:        order.TenantID,
	}
	payment, err := s.storePayment(ctx, params, payload)
	if err != nil {
		if errors.Is(err, ErrOrderNotPayable) {
			m.result = "not_payable"
		}
		return zero, err
	}
	return payment, nil
}

// StatusRefundPending is reported by ConsolidatedStatus when the latest
// payment is PAID but the order never reached a paid state (the money arrived
// after the order was cancelled; operations must refund it manually).
const StatusRefundPending = "REFUND_PENDING"

// statusQueries is the slice of *dbgen.Queries ConsolidatedStatus reads.
type statusQueries interface {
	GetLatestPaymentByOrder(ctx context.Context, orderID pgtype.UUID) (dbgen.Payment, error)
	GetOrderByID(ctx context.Context, id pgtype.UUID) (dbgen.Order, error)
}

var _ statusQueries = (*dbgen.Queries)(nil)

// storePayment inserts the new intent. The provider call above can take
// seconds, so the order is locked and re-checked here: an order that the
// checkout-expiry job, a webhook or a cancel moved out of PENDING_PAYMENT in
// the meantime gets no live payment link.
func (s *Service) storePayment(ctx context.Context, params dbgen.CreatePaymentParams, payload []byte) (dbgen.Payment, error) {
	insert := func(ctx context.Context, q *dbgen.Queries) (dbgen.Payment, error) {
		payment, err := q.CreatePayment(ctx, params)
		if err != nil {
			return dbgen.Payment{}, err
		}
		if err := q.InsertPaymentEvent(ctx, dbgen.InsertPaymentEventParams{
			PaymentID: payment.ID,
			Status:    dbgen.PaymentStatusPENDING,
			Payload:   payload,
		}); err != nil {
			return dbgen.Payment{}, err
		}
		return payment, nil
	}
	if s.Pool == nil {
		return insert(ctx, s.Q)
	}
	var payment dbgen.Payment
	err := txretry.Run(ctx, txretry.DefaultAttempts, func(ctx context.Context) error {
		tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		q := s.Q.WithTx(tx)
		order, err := q.GetOrderByIDForUpdate(ctx, params.OrderID)
		if err != nil {
			return fmt.Errorf("lock order: %w", err)
		}
		if order.Status != dbgen.OrderStatusPENDINGPAYMENT {
			return errNotPayable(order.Status)
		}
		payment, err = insert(ctx, q)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
	return payment, err
}

// ConsolidatedStatus returns the best-known status for an order payment.
func (s *Service) ConsolidatedStatus(ctx context.Context, orderID string) (string, error) {
	if s == nil || s.Q == nil {
		return "", errors.New("payment service not configured")
	}
	orderUUID, err := cart.ToUUID(orderID)
	if err != nil {
		return "", fmt.Errorf("invalid order id: %w", err)
	}
	return consolidatedStatus(ctx, s.Q, orderUUID)
}

func consolidatedStatus(ctx context.Context, q statusQueries, orderUUID pgtype.UUID) (string, error) {
	payment, err := q.GetLatestPaymentByOrder(ctx, orderUUID)
	if err == nil {
		if payment.Status != dbgen.PaymentStatusPAID {
			return string(payment.Status), nil
		}
		ord, err := q.GetOrderByID(ctx, orderUUID)
		if err != nil {
			return "", err
		}
		if orderReachedPaid(ord.Status) {
			return string(payment.Status), nil
		}
		return StatusRefundPending, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	ord, err := q.GetOrderByID(ctx, orderUUID)
	if err != nil {
		return "", err
	}
	switch ord.Status {
	case dbgen.OrderStatusPAID:
		return "PAID", nil
	case dbgen.OrderStatusCANCELLED:
		return "FAILED", nil
	case dbgen.OrderStatusEXPIRED:
		return "EXPIRED", nil
	case dbgen.OrderStatusPENDINGPAYMENT:
		fallthrough
	default:
		return "PENDING", nil
	}
}

// orderReachedPaid reports whether an order status is PAID or a later
// fulfilment state.
func orderReachedPaid(status dbgen.OrderStatus) bool {
	switch status {
	case dbgen.OrderStatusPAID, dbgen.OrderStatusPACKED, dbgen.OrderStatusSHIPPED,
		dbgen.OrderStatusOUTFORDELIVERY, dbgen.OrderStatusDELIVERED:
		return true
	default:
		return false
	}
}

func inferProviderName(p Provider) string {
	switch p.(type) {
	case Midtrans:
		return "midtrans"
	case Xendit:
		return "xendit"
	default:
		return ""
	}
}

func normaliseLabel(value string) string {
	trimmed := strings.TrimSpace(strings.ToLower(value))
	if trimmed == "" {
		return "unknown"
	}
	return trimmed
}

func toJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
