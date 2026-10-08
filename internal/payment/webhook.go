package payment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	redis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/noah-isme/backend-toko/internal/analytics"
	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/catalog"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/obs"
	"github.com/noah-isme/backend-toko/internal/voucher"
)

// Webhook handles payment provider callbacks, including signature verification and settlement.
type Webhook struct {
	Q            *dbgen.Queries
	Pool         *pgxpool.Pool
	Providers    map[string]Provider
	Replay       *redis.Client
	ReplayTTL    time.Duration
	Voucher      VoucherSettler
	Events       *events.Bus
	CatalogCache *catalog.Cache
	Analytics    *analytics.Service
	// Logger is optional; nil disables webhook warnings (including the
	// refund-needed warning, which is then only visible as an event).
	Logger *zerolog.Logger

	// store replaces Q/Pool in unit tests.
	store webhookStore
}

// VoucherSettler records voucher usage as part of order settlement, on the
// settlement transaction's queries so a rollback also undoes the usage row and
// the used_count increment.
type VoucherSettler interface {
	SettleTx(ctx context.Context, q voucher.SettleQueries, code string, orderID pgtype.UUID, userID pgtype.UUID, amount int64) error
}

// webhookQueries is the slice of *dbgen.Queries the webhook runs inside its
// settlement transaction, plus InSavepoint, which runs fn on a nested
// transaction (SAVEPOINT) so a refused settlement can be undone on its own
// while the payment status write survives.
type webhookQueries interface {
	ListInventoryReservationsByOrderForUpdate(ctx context.Context, arg dbgen.ListInventoryReservationsByOrderForUpdateParams) ([]dbgen.InventoryReservation, error)
	GetLatestPaymentByOrderForTenant(ctx context.Context, arg dbgen.GetLatestPaymentByOrderForTenantParams) (dbgen.Payment, error)
	UpdatePaymentStatus(ctx context.Context, arg dbgen.UpdatePaymentStatusParams) error
	InsertPaymentEvent(ctx context.Context, arg dbgen.InsertPaymentEventParams) error
	GetOrderByID(ctx context.Context, id pgtype.UUID) (dbgen.Order, error)
	ListOrderItemsForStock(ctx context.Context, orderID pgtype.UUID) ([]dbgen.ListOrderItemsForStockRow, error)
	TransitionInventoryReservation(ctx context.Context, arg dbgen.TransitionInventoryReservationParams) (dbgen.InventoryReservation, error)
	CommitFlashSaleReservations(ctx context.Context, orderID pgtype.UUID) error
	UpdateOrderStatusIfAllowedForTenant(ctx context.Context, arg dbgen.UpdateOrderStatusIfAllowedForTenantParams) (pgtype.UUID, error)
	ReleaseVariantStock(ctx context.Context, arg dbgen.ReleaseVariantStockParams) error
	ReleaseFlashSaleReservations(ctx context.Context, orderID pgtype.UUID) error
	UpdateOrderStatus(ctx context.Context, arg dbgen.UpdateOrderStatusParams) error
	// Voucher settlement (voucher.SettleQueries), locked last.
	GetVoucherByCodeForUpdate(ctx context.Context, code string) (dbgen.Voucher, error)
	GetVoucherUsageByOrder(ctx context.Context, arg dbgen.GetVoucherUsageByOrderParams) (dbgen.VoucherUsage, error)
	InsertVoucherUsage(ctx context.Context, arg dbgen.InsertVoucherUsageParams) error
	IncreaseVoucherUsedCount(ctx context.Context, id pgtype.UUID) error
	InSavepoint(ctx context.Context, fn func(q webhookQueries) error) error
}

// webhookTx is the settlement transaction.
type webhookTx interface {
	Queries() webhookQueries
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// webhookStore provides the reads made outside the transaction and opens it.
type webhookStore interface {
	GetOrderByID(ctx context.Context, id pgtype.UUID) (dbgen.Order, error)
	GetUserByID(ctx context.Context, id pgtype.UUID) (dbgen.GetUserByIDRow, error)
	Begin(ctx context.Context) (webhookTx, error)
}

// pgWebhookStore is the production webhookStore. Without a Pool the queries
// run without a transaction (and InSavepoint cannot undo anything); only unit
// tests and misconfigured setups do that.
type pgWebhookStore struct {
	q    *dbgen.Queries
	pool *pgxpool.Pool
}

func (s pgWebhookStore) GetOrderByID(ctx context.Context, id pgtype.UUID) (dbgen.Order, error) {
	return s.q.GetOrderByID(ctx, id)
}

func (s pgWebhookStore) GetUserByID(ctx context.Context, id pgtype.UUID) (dbgen.GetUserByIDRow, error) {
	return s.q.GetUserByID(ctx, id)
}

func (s pgWebhookStore) Begin(ctx context.Context) (webhookTx, error) {
	if s.pool == nil {
		return pgWebhookTx{q: txWebhookQueries{Queries: s.q}}, nil
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	return pgWebhookTx{tx: tx, q: txWebhookQueries{Queries: s.q.WithTx(tx), tx: tx}}, nil
}

type pgWebhookTx struct {
	tx pgx.Tx
	q  txWebhookQueries
}

func (t pgWebhookTx) Queries() webhookQueries { return t.q }

func (t pgWebhookTx) Commit(ctx context.Context) error {
	if t.tx == nil {
		return nil
	}
	return t.tx.Commit(ctx)
}

func (t pgWebhookTx) Rollback(ctx context.Context) error {
	if t.tx == nil {
		return nil
	}
	return t.tx.Rollback(ctx)
}

// txWebhookQueries binds the generated queries to a transaction and opens pgx
// nested transactions (SAVEPOINTs) on it.
type txWebhookQueries struct {
	*dbgen.Queries
	tx pgx.Tx
}

func (t txWebhookQueries) InSavepoint(ctx context.Context, fn func(q webhookQueries) error) error {
	if t.tx == nil {
		return fn(t)
	}
	sp, err := t.tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("savepoint: %w", err)
	}
	if err := fn(txWebhookQueries{Queries: t.WithTx(sp), tx: sp}); err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return errors.Join(err, fmt.Errorf("rollback savepoint: %w", rbErr))
		}
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("release savepoint: %w", err)
	}
	return nil
}

var _ webhookQueries = txWebhookQueries{}

// webhookQueries carries the voucher settlement queries, so the settler runs
// on the transaction.
var _ voucher.SettleQueries = webhookQueries(nil)

func (h Webhook) storeOrDefault() webhookStore {
	if h.store != nil {
		return h.store
	}
	return pgWebhookStore{q: h.Q, pool: h.Pool}
}

// webhookError is a non-2xx response decided inside the settlement.
type webhookError struct {
	status int
	code   string
	err    error
}

func (e *webhookError) Error() string { return e.err.Error() }

func whErr(status int, code string, err error) *webhookError {
	return &webhookError{status: status, code: code, err: err}
}

// Refund-needed reasons carried in the payment.refund_needed event.
const (
	refundReasonOrderNotPayable   = "order_not_payable"
	refundReasonNoReservation     = "no_committable_reservation"
	refundNeededLogMessage        = "payment received for non-payable order: refund needed"
	refundNeededEmitErrLogMessage = "payment.refund_needed event could not be emitted; refund this payment manually"
	downgradeIgnoredLogMessage    = "payment webhook ignored: payment already PAID, non-PAID status cannot downgrade it"
	refundedTerminalLogMessage    = "payment webhook ignored: payment already REFUNDED (terminal)"
	providerRefundIgnoredLogMsg   = "provider refund notification ignored; use admin mark-refunded"
)

var (
	errSettleOrderNotPayable = errors.New("order cannot move to PAID")
	errSettleNoReservation   = errors.New("no committable reservation")
)

// webhookOutcome is what the settlement transaction decided.
type webhookOutcome struct {
	order         dbgen.Order
	payment       dbgen.Payment
	newStatus     dbgen.PaymentStatus
	settled       bool   // this tx moved the order to PAID
	orderCanceled bool   // this tx cancelled the order
	refundReason  string // non-empty: this tx moved the payment to PAID but the order could not be settled
	ignored       bool   // payment was already PAID and the delivery carried a non-PAID status: nothing was written
	provider      string // verified provider key of the delivery (the {provider} path parameter), metric label
	productSlugs  map[string]struct{}
}

// Handle processes webhook callbacks for the configured payment provider(s).
func (h Webhook) Handle(w http.ResponseWriter, r *http.Request) {
	if (h.Q == nil && h.store == nil) || h.Providers == nil {
		common.JSONError(w, http.StatusInternalServerError, "PAYMENT_NOT_CONFIGURED", "webhook unavailable", nil)
		return
	}
	ctx, span := otel.Tracer("payment.Webhook").Start(r.Context(), "PaymentWebhook.Handle")
	defer span.End()
	r = r.WithContext(ctx)

	providerKey := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "provider")))
	providerLabel := normaliseLabel(providerKey)
	outcome := "error"
	defer func() {
		if obs.PaymentWebhookTotal != nil {
			obs.PaymentWebhookTotal.WithLabelValues(providerLabel, outcome).Inc()
		}
	}()
	span.SetAttributes(attribute.String("payment.webhook.provider", providerKey))

	provider, ok := h.Providers[providerKey]
	if !ok {
		span.RecordError(errors.New("unknown provider"))
		common.JSONError(w, http.StatusNotFound, "PROVIDER_NOT_SUPPORTED", "unknown provider", nil)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		span.RecordError(err)
		common.JSONError(w, http.StatusBadRequest, "INVALID_BODY", "unable to read payload", nil)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	result, err := provider.VerifyWebhook(r, body)
	if err != nil {
		span.RecordError(err)
		common.JSONError(w, http.StatusBadRequest, "WEBHOOK_INVALID", err.Error(), nil)
		return
	}
	if !result.Valid {
		span.RecordError(errors.New("invalid signature"))
		common.JSONError(w, http.StatusUnauthorized, "INVALID_SIGNATURE", "signature verification failed", nil)
		return
	}
	if h.Replay != nil && h.ReplayTTL > 0 {
		key := fmt.Sprintf("wh:%s:%s", providerKey, common.Sha256Hex(string(body)))
		ok, err := h.Replay.SetNX(r.Context(), key, "1", h.ReplayTTL).Result()
		if err != nil {
			span.RecordError(err)
			common.JSONError(w, http.StatusInternalServerError, "REPLAY_STORE_ERROR", err.Error(), nil)
			return
		}
		if !ok {
			span.AddEvent("payment webhook replay prevented")
			common.JSONError(w, http.StatusConflict, "REPLAY", "duplicate webhook", nil)
			return
		}
		// Every non-2xx exit from here on frees the key, so the provider's
		// retry of a failed or aborted delivery is processed instead of being
		// answered 409 REPLAY; a 204 keeps it to short-circuit duplicates.
		defer func() {
			if outcome == "success" {
				return
			}
			if err := h.Replay.Del(context.WithoutCancel(ctx), key).Err(); err != nil {
				span.RecordError(err)
				h.logError(err, result.OrderID, "", "payment webhook: could not release replay key")
			}
		}()
	}
	if result.ProviderPayload == nil {
		result.ProviderPayload = body
	}
	orderUUID, err := cart.ToUUID(result.OrderID)
	if err != nil {
		span.RecordError(err)
		common.JSONError(w, http.StatusBadRequest, "INVALID_ORDER_ID", "invalid order identifier", nil)
		return
	}
	span.SetAttributes(attribute.String("order.id", result.OrderID))
	ctx = r.Context()
	store := h.storeOrDefault()

	// Tenant source: providers send no tenant header, so the request resolves
	// to the default tenant. Take the tenant from the order itself with a
	// plain, unlocked read (no lock, so the global lock order is unchanged).
	orderRef, err := store.GetOrderByID(ctx, orderUUID)
	if err != nil {
		span.RecordError(err)
		if errors.Is(err, pgx.ErrNoRows) {
			common.JSONError(w, http.StatusNotFound, "PAYMENT_NOT_FOUND", "payment not found", nil)
			return
		}
		common.JSONError(w, http.StatusInternalServerError, "ORDER_FETCH_ERROR", err.Error(), nil)
		return
	}
	tenantID := orderRef.TenantID

	tx, err := store.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		common.JSONError(w, http.StatusInternalServerError, "TX_ERROR", err.Error(), nil)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	res, whe := h.settleInTx(ctx, tx.Queries(), tenantID, orderUUID, result)
	if whe != nil {
		span.RecordError(whe)
		common.JSONError(w, whe.status, whe.code, whe.err.Error(), nil)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		span.RecordError(err)
		common.JSONError(w, http.StatusInternalServerError, "TX_COMMIT_ERROR", err.Error(), nil)
		return
	}
	if res.ignored {
		span.SetAttributes(attribute.String("payment.webhook.status", "ignored_after_paid"))
		outcome = "success"
		w.WriteHeader(http.StatusNoContent)
		return
	}
	span.SetAttributes(attribute.String("payment.webhook.status", string(res.newStatus)))

	order, payment, newStatus := res.order, res.payment, res.newStatus
	if res.settled {
		for slug := range res.productSlugs {
			h.invalidateProductCache(ctx, slug)
		}
		h.clearAnalyticsCache(ctx)
	}
	if res.refundReason != "" {
		res.provider = providerLabel
		h.emitRefundNeeded(ctx, res)
	}
	if h.Events != nil {
		canceled := events.OrderCanceled{OrderID: order.ID, PaymentID: payment.ID, Status: string(newStatus), UserID: order.UserID}
		payload := map[string]any{
			"orderId":   cart.UUIDString(order.ID),
			"paymentId": cart.UUIDString(payment.ID),
			"status":    string(newStatus),
		}
		if order.UserID.Valid {
			payload["userId"] = cart.UUIDString(order.UserID)
		}
		if user, err := store.GetUserByID(ctx, order.UserID); err == nil && user.Email != "" {
			payload["email"] = user.Email
			canceled.Email = user.Email
		}
		switch newStatus {
		case dbgen.PaymentStatusPAID:
			// Only the delivery that actually settled the order announces it;
			// duplicates and refund-needed payments emit no order.paid.
			if res.settled {
				_, _ = h.Events.Emit(ctx, events.TopicOrderPaid, order.ID, payload)
			}
		case dbgen.PaymentStatusFAILED:
			_, _ = h.Events.Emit(ctx, events.TopicPaymentFailed, order.ID, payload)
			if res.orderCanceled {
				_, _ = h.Events.Emit(ctx, events.TopicOrderCanceled, order.ID, events.OrderCanceledPayload(canceled))
			}
		case dbgen.PaymentStatusEXPIRED:
			_, _ = h.Events.Emit(ctx, events.TopicPaymentExpired, order.ID, payload)
			if res.orderCanceled {
				_, _ = h.Events.Emit(ctx, events.TopicOrderCanceled, order.ID, events.OrderCanceledPayload(canceled))
			}
		}
	}
	outcome = "success"
	w.WriteHeader(http.StatusNoContent)
}

// settleInTx runs the webhook's database work inside the settlement
// transaction. Lock order, for every status, is the global one: the order's
// reservations (FOR UPDATE ORDER BY id) first, then the latest payment row
// (FOR UPDATE), then the order row (taken by the conditional status update),
// then the voucher: reservations -> payment -> order -> voucher (the voucher
// row is locked last; no other voucher writer holds reservation/payment/order
// locks, see plan Context 1c).
func (h Webhook) settleInTx(ctx context.Context, q webhookQueries, tenantID, orderID pgtype.UUID, result WebhookVerifyResult) (webhookOutcome, *webhookError) {
	var out webhookOutcome
	reservations, err := q.ListInventoryReservationsByOrderForUpdate(ctx, dbgen.ListInventoryReservationsByOrderForUpdateParams{TenantID: tenantID, OrderID: orderID})
	if err != nil {
		return out, whErr(http.StatusInternalServerError, "RESERVATIONS_ERROR", err)
	}
	payment, err := q.GetLatestPaymentByOrderForTenant(ctx, dbgen.GetLatestPaymentByOrderForTenantParams{TenantID: tenantID, OrderID: orderID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, whErr(http.StatusNotFound, "PAYMENT_NOT_FOUND", errors.New("payment not found"))
		}
		return out, whErr(http.StatusInternalServerError, "PAYMENT_FETCH_ERROR", err)
	}
	if result.Amount > 0 && payment.Amount.Valid && payment.Amount.Int64 != result.Amount {
		return out, whErr(http.StatusBadRequest, "AMOUNT_MISMATCH", errors.New("provider amount mismatch"))
	}
	newStatus := normaliseWebhookStatus(result.Status)
	// Derived from the locked read: only the delivery that moves the payment
	// to PAID settles (or flags a refund); a duplicate sees PAID already.
	shouldSettle := newStatus == dbgen.PaymentStatusPAID && payment.Status != dbgen.PaymentStatusPAID

	// REFUNDED is terminal: once an admin marked the payment refunded, no
	// delivery (a re-sent settlement or pending) may write it back, settle
	// the order again or re-flag a refund. A provider REFUNDED notification is
	// acknowledged and ignored whatever the payment's state, so admin
	// mark-refunded stays the single writer of REFUNDED on this path.
	if payment.Status == dbgen.PaymentStatusREFUNDED || newStatus == dbgen.PaymentStatusREFUNDED {
		msg := providerRefundIgnoredLogMsg
		if payment.Status == dbgen.PaymentStatusREFUNDED {
			msg = refundedTerminalLogMessage
		}
		if h.Logger != nil {
			h.Logger.Warn().Str("orderId", cart.UUIDString(orderID)).Str("paymentId", cart.UUIDString(payment.ID)).
				Str("paymentStatus", string(payment.Status)).Str("incomingStatus", string(newStatus)).Msg(msg)
		}
		out.ignored = true
		return out, nil
	}

	// PAID is terminal for the payment: a later non-PAID delivery (an
	// out-of-order pending/failed/expired notification) must not downgrade it,
	// release stock or touch the order, and a following PAID delivery must not
	// look like a fresh payment. Acknowledge it with a 204 and write nothing.
	if payment.Status == dbgen.PaymentStatusPAID && newStatus != dbgen.PaymentStatusPAID {
		if h.Logger != nil {
			h.Logger.Warn().Str("orderId", cart.UUIDString(orderID)).Str("paymentId", cart.UUIDString(payment.ID)).
				Str("incomingStatus", string(newStatus)).Msg(downgradeIgnoredLogMessage)
		}
		out.ignored = true
		return out, nil
	}

	if err := q.UpdatePaymentStatus(ctx, dbgen.UpdatePaymentStatusParams{
		ID:              payment.ID,
		Status:          newStatus,
		ProviderPayload: result.ProviderPayload,
	}); err != nil {
		return out, whErr(http.StatusInternalServerError, "PAYMENT_UPDATE_ERROR", err)
	}
	_ = q.InsertPaymentEvent(ctx, dbgen.InsertPaymentEventParams{
		PaymentID: payment.ID,
		Status:    newStatus,
		Payload:   result.ProviderPayload,
	})
	payment.Status = newStatus

	order, err := q.GetOrderByID(ctx, payment.OrderID)
	if err != nil {
		return out, whErr(http.StatusInternalServerError, "ORDER_FETCH_ERROR", err)
	}
	out.payment, out.newStatus = payment, newStatus

	switch newStatus {
	case dbgen.PaymentStatusPAID:
		if shouldSettle {
			if whe := h.settlePaid(ctx, q, tenantID, &order, reservations, &out); whe != nil {
				return out, whe
			}
		}
	case dbgen.PaymentStatusFAILED, dbgen.PaymentStatusEXPIRED:
		// Release in variant_id order, like checkout and every other release
		// path, so concurrent transactions lock product_variants rows in one
		// order (the reservation rows themselves are already locked by id).
		for _, reservation := range sortedByVariant(reservations) {
			if _, transitionErr := q.TransitionInventoryReservation(ctx, dbgen.TransitionInventoryReservationParams{
				ID: reservation.ID, FromStatus: dbgen.InventoryReservationStatusRESERVED, ToStatus: dbgen.InventoryReservationStatusRELEASED,
			}); transitionErr == nil {
				if releaseErr := q.ReleaseVariantStock(ctx, dbgen.ReleaseVariantStockParams{ID: reservation.VariantID, Qty: reservation.Qty}); releaseErr != nil {
					return out, whErr(http.StatusInternalServerError, "STOCK_RELEASE_FAILED", releaseErr)
				}
			} else if !errors.Is(transitionErr, pgx.ErrNoRows) {
				return out, whErr(http.StatusInternalServerError, "RESERVATION_RELEASE_FAILED", transitionErr)
			}
		}
		if err := q.ReleaseFlashSaleReservations(ctx, order.ID); err != nil {
			return out, whErr(http.StatusInternalServerError, "FLASH_SALE_RELEASE_FAILED", err)
		}
		if order.Status == dbgen.OrderStatusPENDINGPAYMENT {
			if err := q.UpdateOrderStatus(ctx, dbgen.UpdateOrderStatusParams{ID: order.ID, Status: dbgen.OrderStatusCANCELLED}); err == nil {
				out.orderCanceled = true
				order.Status = dbgen.OrderStatusCANCELLED
			}
		}
	}
	out.order = order
	return out, nil
}

// settlePaid settles the order for a payment this transaction just moved to
// PAID. Reservations are committed before the order is moved, and the order
// moves only through the conditional PENDING_PAYMENT -> PAID transition, all
// inside a savepoint: when the order cannot move to PAID, or no reservation
// was committable although the order has reservation rows, the savepoint is
// rolled back (no stock, flash-sale or voucher settlement), the payment stays
// PAID and the outcome carries a refund-needed reason.
func (h Webhook) settlePaid(ctx context.Context, q webhookQueries, tenantID pgtype.UUID, order *dbgen.Order, reservations []dbgen.InventoryReservation, out *webhookOutcome) *webhookError {
	if order.Status != dbgen.OrderStatusPENDINGPAYMENT {
		out.refundReason = refundReasonOrderNotPayable
		return nil
	}
	err := q.InSavepoint(ctx, func(sq webhookQueries) error {
		committed := 0
		for _, reservation := range reservations {
			if _, err := sq.TransitionInventoryReservation(ctx, dbgen.TransitionInventoryReservationParams{
				ID:         reservation.ID,
				FromStatus: dbgen.InventoryReservationStatusRESERVED,
				ToStatus:   dbgen.InventoryReservationStatusCOMMITTED,
			}); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					continue // not RESERVED any more: counted as not committed
				}
				return whErr(http.StatusInternalServerError, "RESERVATION_COMMIT_FAILED", err)
			}
			committed++
		}
		if len(reservations) > 0 && committed == 0 {
			return errSettleNoReservation
		}
		if err := sq.CommitFlashSaleReservations(ctx, order.ID); err != nil {
			return whErr(http.StatusInternalServerError, "FLASH_SALE_COMMIT_FAILED", err)
		}
		if _, err := sq.UpdateOrderStatusIfAllowedForTenant(ctx, dbgen.UpdateOrderStatusIfAllowedForTenantParams{
			TenantID: tenantID, ID: order.ID, Status: dbgen.OrderStatusPAID,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errSettleOrderNotPayable
			}
			return whErr(http.StatusInternalServerError, "ORDER_UPDATE_ERROR", err)
		}
		return nil
	})
	var whe *webhookError
	switch {
	case err == nil:
	case errors.Is(err, errSettleNoReservation):
		out.refundReason = refundReasonNoReservation
		return nil
	case errors.Is(err, errSettleOrderNotPayable):
		out.refundReason = refundReasonOrderNotPayable
		// The order moved after our read; report its current status.
		if current, readErr := q.GetOrderByID(ctx, order.ID); readErr == nil {
			*order = current
		}
		return nil
	case errors.As(err, &whe):
		return whe
	default:
		return whErr(http.StatusInternalServerError, "SETTLEMENT_FAILED", err)
	}
	order.Status = dbgen.OrderStatusPAID
	out.settled = true

	items, err := q.ListOrderItemsForStock(ctx, order.ID)
	if err != nil {
		return whErr(http.StatusInternalServerError, "ORDER_ITEMS_ERROR", err)
	}
	out.productSlugs = make(map[string]struct{})
	for _, it := range items {
		if slug := strings.TrimSpace(it.Slug); slug != "" {
			out.productSlugs[slug] = struct{}{}
		}
	}
	if h.Voucher != nil && order.AppliedVoucherCode.Valid {
		code := strings.TrimSpace(order.AppliedVoucherCode.String)
		if code != "" {
			amount := order.PricingDiscount
			if amount < 0 {
				amount = 0
			}
			if err := h.Voucher.SettleTx(ctx, q, code, order.ID, order.UserID, amount); err != nil {
				return whErr(http.StatusInternalServerError, "VOUCHER_SETTLEMENT_FAILED", err)
			}
		}
	}
	return nil
}

// emitRefundNeeded records a payment that arrived for an order that could not
// be settled. The payment stays PAID; operations refund it manually.
func (h Webhook) emitRefundNeeded(ctx context.Context, res webhookOutcome) {
	orderID := cart.UUIDString(res.order.ID)
	paymentID := cart.UUIDString(res.payment.ID)
	// No paid-lineage exemption: this runs only when this delivery moved its
	// payment to PAID and the order could not follow, so an order that is
	// already PAID means a second, genuine payment that must be refunded.
	// Downgrade false alarms are handled earlier, in settleInTx.
	if h.Logger != nil {
		h.Logger.Warn().Str("orderId", orderID).Str("paymentId", paymentID).
			Str("orderStatus", string(res.order.Status)).Str("reason", res.refundReason).
			Msg(refundNeededLogMessage)
	}
	obs.IncPaymentRefundNeeded(res.provider, res.refundReason)
	if h.Events == nil {
		h.logError(errors.New("event bus not configured"), orderID, paymentID, refundNeededEmitErrLogMessage)
		return
	}
	var amount int64
	if res.payment.Amount.Valid {
		amount = res.payment.Amount.Int64
	}
	payload := map[string]any{
		"orderId":     orderID,
		"paymentId":   paymentID,
		"amount":      amount,
		"orderStatus": string(res.order.Status),
		"reason":      res.refundReason,
	}
	if _, err := h.Events.Emit(ctx, events.TopicPaymentRefundNeeded, res.order.ID, payload); err != nil {
		h.logError(err, orderID, paymentID, refundNeededEmitErrLogMessage)
	}
}

func (h Webhook) logError(err error, orderID, paymentID, msg string) {
	if h.Logger == nil {
		return
	}
	ev := h.Logger.Error().Err(err).Str("orderId", orderID)
	if paymentID != "" {
		ev = ev.Str("paymentId", paymentID)
	}
	ev.Msg(msg)
}

func (h Webhook) invalidateProductCache(ctx context.Context, slug string) {
	if strings.TrimSpace(slug) == "" {
		return
	}
	if h.CatalogCache != nil {
		h.CatalogCache.InvalidateProduct(ctx, slug)
	}
}

func (h Webhook) clearAnalyticsCache(ctx context.Context) {
	if h.Analytics != nil {
		h.Analytics.Clear(ctx)
	}
}

func normaliseWebhookStatus(status string) dbgen.PaymentStatus {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PAID", "SUCCESS", "SETTLED":
		return dbgen.PaymentStatusPAID
	case "FAILED", "CANCELED", "DENY":
		return dbgen.PaymentStatusFAILED
	case "EXPIRED":
		return dbgen.PaymentStatusEXPIRED
	case "REFUNDED", "REFUND":
		return dbgen.PaymentStatusREFUNDED
	default:
		return dbgen.PaymentStatusPENDING
	}
}
