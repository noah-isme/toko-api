package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/obs"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// Service coordinates payment intents and status retrieval.
type Service struct {
	Q               *dbgen.Queries
	Provider        Provider
	IntentTTL       time.Duration
	CallbackBaseURL string
	// Pool runs the payable guard transaction in CreateIntent. Nil skips the
	// guard with a warning (unit tests only).
	Pool *pgxpool.Pool
	// Logger is optional; nil disables payment warnings.
	Logger *zerolog.Logger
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

// CreateIntent creates (or reuses) a payment intent for the provided order.
func (s *Service) CreateIntent(ctx context.Context, orderID string, amount int64, channel string, cbBase string) (dbgen.Payment, error) {
	var zero dbgen.Payment
	if s == nil || s.Q == nil || s.Provider == nil {
		return zero, errors.New("payment service not configured")
	}
	ctx, span := otel.Tracer("payment.Service").Start(ctx, "PaymentService.CreateIntent")
	defer span.End()

	start := time.Now()
	providerName := inferProviderName(s.Provider)
	channelLabel := normaliseLabel(channel)
	result := "error"
	defer func() {
		span.SetAttributes(
			attribute.String("payment.provider", providerName),
			attribute.String("payment.channel", channelLabel),
			attribute.Float64("payment.intent.duration_ms", obs.DurationMillis(time.Since(start))),
			attribute.String("payment.intent.result", result),
		)
		if obs.PaymentIntentTotal != nil {
			obs.PaymentIntentTotal.WithLabelValues(providerName, channelLabel, result).Inc()
		}
	}()
	if cbBase == "" {
		cbBase = s.CallbackBaseURL
	}
	ttl := s.IntentTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	orderUUID, err := cart.ToUUID(orderID)
	if err != nil {
		return zero, fmt.Errorf("invalid order id: %w", err)
	}
	span.SetAttributes(attribute.String("order.id", orderID))
	order, err := s.Q.GetOrderByID(ctx, orderUUID)
	if err != nil {
		return zero, err
	}
	// Never trust order.TenantID alone: the caller's tenant must own the order.
	tenantUUID, ok := tenantFromContext(ctx)
	if !ok || !cart.UUIDEqual(tenantUUID, order.TenantID) {
		return zero, common.NewAppError("NOT_FOUND", "order not found", http.StatusNotFound, nil)
	}
	if order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		return zero, errOrderNotPayable(fmt.Sprintf("order status %s does not allow payment", order.Status))
	}
	expectedAmount := order.PricingTotal
	if amount > 0 && amount != expectedAmount {
		return zero, fmt.Errorf("amount mismatch: got %d expected %d", amount, expectedAmount)
	}
	// Refuse a payment for an order whose stock reservation is gone, and cancel
	// it, before reusing or creating an intent.
	if s.Pool != nil {
		liveUntil, err := s.runPayableGuard(ctx, tenantUUID, order)
		if err != nil {
			return zero, err
		}
		// The provider intent must not outlive the stock reservation.
		ttl = capIntentTTL(ttl, liveUntil, time.Now())
	} else if s.Logger != nil {
		s.Logger.Warn().Str("orderId", orderID).Msg("payment: no database pool configured; payable guard skipped")
	}

	existing, err := s.Q.GetLatestPaymentByOrder(ctx, orderUUID)
	if err == nil {
		if existing.Status == dbgen.PaymentStatusPAID {
			return zero, errors.New("order already paid")
		}
		if existing.Status == dbgen.PaymentStatusPENDING {
			if !existing.ExpiresAt.Valid || existing.ExpiresAt.Time.After(time.Now()) {
				if existing.Provider.Valid {
					providerName = normaliseLabel(existing.Provider.String)
				}
				result = "reused"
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
	providerName = resp.Provider
	if providerName == "" {
		providerName = inferProviderName(s.Provider)
	}
	providerName = normaliseLabel(providerName)
	result = "success"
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
	payment, err := s.Q.CreatePayment(ctx, dbgen.CreatePaymentParams{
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
	})
	if err != nil {
		return zero, err
	}
	_ = s.Q.InsertPaymentEvent(ctx, dbgen.InsertPaymentEventParams{
		PaymentID: payment.ID,
		Status:    dbgen.PaymentStatusPENDING,
		Payload:   payload,
	})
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
