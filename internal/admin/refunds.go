package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// MarkRefundedEvent is the payment_events payload "event" of an admin drain.
const MarkRefundedEvent = "admin.mark_refunded"

// refundTxQueries is what MarkRefunded runs inside its transaction.
type refundTxQueries interface {
	AdminMarkPaymentRefunded(ctx context.Context, arg dbgen.AdminMarkPaymentRefundedParams) (dbgen.AdminMarkPaymentRefundedRow, error)
	InsertPaymentEvent(ctx context.Context, arg dbgen.InsertPaymentEventParams) error
}

var _ refundTxQueries = (*dbgen.Queries)(nil)

// refundTxRunner runs fn inside one database transaction and commits when fn
// returns nil. Tests replace it to observe that both writes share the tx.
type refundTxRunner func(ctx context.Context, fn func(q refundTxQueries) error) error

func (h *OrdersHandler) refundTx() refundTxRunner {
	if h.runRefundTx != nil {
		return h.runRefundTx
	}
	if h.Pool == nil {
		return nil
	}
	pool := h.Pool
	return func(ctx context.Context, fn func(q refundTxQueries) error) error {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin mark-refunded tx: %w", err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		if err := fn(dbgen.New(tx)); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit mark-refunded tx: %w", err)
		}
		return nil
	}
}

type refundNeededPaymentDTO struct {
	ID            string  `json:"id"`
	OrderID       string  `json:"orderId"`
	OrderNumber   *string `json:"orderNumber,omitempty"`
	Provider      string  `json:"provider"`
	Amount        int64   `json:"amount"`
	OrderStatus   string  `json:"orderStatus"`
	PaidAt        string  `json:"paidAt"`
	CustomerEmail *string `json:"customerEmail,omitempty"`
}

// ListRefundNeeded handles GET /api/v1/admin/payments/refund-needed: the
// tenant's orders whose latest payment is PAID while the order is outside the
// paid lineage (consolidated status REFUND_PENDING).
func (h *OrdersHandler) ListRefundNeeded(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.Q == nil {
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "admin queries not configured", nil)
		return
	}
	page, limit, offset := parseListQuery(r)
	ctx := r.Context()
	tenantID := tenantIDFromContext(ctx)
	total, err := h.Q.AdminCountRefundNeededPayments(ctx, tenantID)
	if err != nil {
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to count refund-needed payments", nil)
		return
	}
	rows, err := h.Q.AdminListRefundNeededPayments(ctx, dbgen.AdminListRefundNeededPaymentsParams{
		TenantID:    tenantID,
		LimitValue:  int32(limit),
		OffsetValue: int32(offset),
	})
	if err != nil {
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to list refund-needed payments", nil)
		return
	}
	items := make([]refundNeededPaymentDTO, 0, len(rows))
	for _, row := range rows {
		var amount int64
		if row.Amount.Valid {
			amount = row.Amount.Int64
		}
		items = append(items, refundNeededPaymentDTO{
			ID:            uuidString(row.ID),
			OrderID:       uuidString(row.OrderID),
			OrderNumber:   nullableString(row.OrderNumber),
			Provider:      row.Provider.String,
			Amount:        amount,
			OrderStatus:   strings.ToLower(string(row.OrderStatus)),
			PaidAt:        timestamp(row.PaidAt).UTC().Format(timeLayout),
			CustomerEmail: nullableString(row.Email),
		})
	}
	writePaginated(w, items, page, limit, total)
}

// MarkRefunded handles POST /api/v1/admin/payments/{id}/mark-refunded. It is a
// manual operations action: the refund has been made at the provider by hand,
// and this records it. No provider refund is triggered. The status change and
// its payment_events row are written in one transaction.
func (h *OrdersHandler) MarkRefunded(w http.ResponseWriter, r *http.Request) {
	if h == nil {
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "admin transactions not configured", nil)
		return
	}
	runTx := h.refundTx()
	if runTx == nil {
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "admin transactions not configured", nil)
		return
	}
	id, err := parsePGUUID(chi.URLParam(r, "id"))
	if err != nil {
		common.JSONError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid payment id", nil)
		return
	}
	ctx := r.Context()
	tenantID := tenantIDFromContext(ctx)
	var row dbgen.AdminMarkPaymentRefundedRow
	err = runTx(ctx, func(q refundTxQueries) error {
		var txErr error
		row, txErr = q.AdminMarkPaymentRefunded(ctx, dbgen.AdminMarkPaymentRefundedParams{ID: id, TenantID: tenantID})
		if txErr != nil {
			return txErr
		}
		payload, _ := json.Marshal(map[string]any{
			"event":   MarkRefundedEvent,
			"orderId": uuidString(row.OrderID),
			"actorId": actorID(r),
		})
		if txErr = q.InsertPaymentEvent(ctx, dbgen.InsertPaymentEventParams{
			PaymentID: row.ID,
			Status:    dbgen.PaymentStatusREFUNDED,
			Payload:   payload,
		}); txErr != nil {
			return fmt.Errorf("insert payment event: %w", txErr)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			common.JSONError(w, http.StatusConflict, "NOT_REFUNDABLE", "payment is not in the refund-needed set", nil)
			return
		}
		common.JSONError(w, http.StatusInternalServerError, "INTERNAL", "failed to mark payment refunded", nil)
		return
	}
	if info, ok := ctx.Value(refundAuditKey{}).(*refundAuditInfo); ok && info != nil {
		info.orderID = uuidString(row.OrderID)
		if row.Amount.Valid {
			amount := row.Amount.Int64
			info.amount = &amount
		}
	}
	common.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"id":      uuidString(row.ID),
		"orderId": uuidString(row.OrderID),
		"status":  strings.ToLower(string(row.Status)),
	}})
}

func actorID(r *http.Request) string {
	if userID, ok := common.UserID(r.Context()); ok {
		return userID
	}
	return ""
}

type refundAuditKey struct{}

// refundAuditInfo carries what MarkRefunded learned to the audit middleware,
// which only sees its own request after the handler returns.
type refundAuditInfo struct {
	orderID string
	amount  *int64
}

// RefundAuditCarrier must wrap the audit middleware of the mark-refunded route
// so MarkRefundedAuditMetadata can read what the handler recorded.
func RefundAuditCarrier(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), refundAuditKey{}, &refundAuditInfo{})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// MarkRefundedAuditMetadata is the audit MetadataFunc of the mark-refunded
// route. audit_logs has no tenant_id column, so the metadata is the only
// tenant trace of the action.
func MarkRefundedAuditMetadata(r *http.Request, _ int) map[string]any {
	meta := map[string]any{}
	if tenantID, ok := tenant.FromContext(r.Context()); ok {
		meta["tenantId"] = tenantID
	}
	if info, ok := r.Context().Value(refundAuditKey{}).(*refundAuditInfo); ok && info != nil {
		if info.orderID != "" {
			meta["orderId"] = info.orderID
		}
		if info.amount != nil {
			meta["amount"] = *info.amount
		}
	}
	return meta
}
