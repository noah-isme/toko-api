package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/noah-isme/backend-toko/internal/cart"
	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/db/txretry"
	"github.com/noah-isme/backend-toko/internal/events"
	"github.com/noah-isme/backend-toko/internal/payment"
	"github.com/noah-isme/backend-toko/internal/pricing"
	"github.com/noah-isme/backend-toko/internal/shipping"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// allowedPaymentMethods mirrors the contract enum in
// docs/contracts/checkout.md.
var allowedPaymentMethods = map[string]struct{}{
	"bank_transfer":   {},
	"virtual_account": {},
	"credit_card":     {},
	"ewallet_gopay":   {},
	"ewallet_ovo":     {},
	"ewallet_dana":    {},
}

// Input is the request shape for POST /api/v1/checkout, matching the contract.
// The shipping price is always quoted on the server from ShippingService
// ("<courier>-<service>") and the stored address. ShippingCost is optional and
// only asserts the price the shopper was shown: Create refuses a request whose
// ShippingCost differs from the server quote, and never charges it.
type Input struct {
	CartID            string  `json:"cartId"`
	ShippingAddressID string  `json:"shippingAddressId"`
	ShippingService   string  `json:"shippingService"`
	ShippingCost      *int64  `json:"shippingCost"`
	PaymentMethod     string  `json:"paymentMethod"`
	Notes             *string `json:"notes"`
}

// Output is the response shape for POST /api/v1/checkout, matching the contract.
type Output struct {
	OrderID       string     `json:"orderId"`
	OrderNumber   string     `json:"orderNumber"`
	Status        string     `json:"status"`
	Total         int64      `json:"total"`
	Currency      string     `json:"currency"`
	PaymentMethod string     `json:"paymentMethod"`
	PaymentURL    string     `json:"paymentUrl"`
	PaymentExpiry *time.Time `json:"paymentExpiry"`
	CreatedAt     time.Time  `json:"createdAt"`
}

// DraftOutput is the checkout review payload: everything the shopper needs to
// confirm before an order exists. Field names mirror the storefront's
// OrderDraftSchema.
type DraftOutput struct {
	CartID         string              `json:"cartId"`
	Address        DraftAddress        `json:"address"`
	ShippingOption DraftShippingOption `json:"shippingOption"`
	PaymentMethod  string              `json:"paymentMethod,omitempty"`
	Notes          string              `json:"notes,omitempty"`
	Totals         DraftTotals         `json:"totals"`
}

type DraftAddress struct {
	ReceiverName string `json:"receiverName"`
	Phone        string `json:"phone"`
	AddressLine1 string `json:"addressLine1"`
	AddressLine2 string `json:"addressLine2,omitempty"`
	City         string `json:"city"`
	Province     string `json:"province"`
	PostalCode   string `json:"postalCode"`
	Country      string `json:"country"`
}

type DraftShippingOption struct {
	ID      string `json:"id"`
	Courier string `json:"courier"`
	Service string `json:"service"`
	// ETD and Cost come from the server quote; ETD is omitted when the
	// provider did not return one.
	ETD  string `json:"etd,omitempty"`
	Cost int64  `json:"cost"`
}

type DraftTotals struct {
	Subtotal int64 `json:"subtotal"`
	Discount int64 `json:"discount"`
	Tax      int64 `json:"tax"`
	Shipping int64 `json:"shipping"`
	Total    int64 `json:"total"`
}

type Service struct {
	Q                       *dbgen.Queries
	Pool                    *pgxpool.Pool
	CartSvc                 *cart.Service
	PaymentSvc              *payment.Service
	Shipping                *shipping.Quoter // server-side shipping quotes; nil makes checkout and draft answer 503
	TaxBps                  int
	Currency                string
	Events                  *events.Bus
	InventoryReservationTTL time.Duration
	// Logger is optional; nil disables checkout warnings.
	Logger *zerolog.Logger
}

// intentCreator is the slice of *payment.Service that checkout needs.
type intentCreator interface {
	CreateIntent(ctx context.Context, orderID string, amount int64, channel, cbBase string) (dbgen.Payment, error)
}

// attachPaymentIntent asks the provider for a payment intent and copies its
// redirect URL and expiry into out. A provider error is logged, not returned:
// the order stays pending_payment with an empty paymentUrl and a nil
// paymentExpiry, and the customer can retry via POST /payments/intent.
func attachPaymentIntent(ctx context.Context, creator intentCreator, logger *zerolog.Logger, out *Output, amount int64, method string) {
	pay, err := creator.CreateIntent(ctx, out.OrderID, amount, method, "")
	if err != nil {
		if logger != nil {
			logger.Warn().Err(err).Str("orderId", out.OrderID).Msg("checkout: payment intent not created; customer can retry via POST /payments/intent")
		}
		return
	}
	if pay.RedirectUrl.Valid {
		out.PaymentURL = pay.RedirectUrl.String
	}
	if pay.ExpiresAt.Valid {
		t := pay.ExpiresAt.Time
		out.PaymentExpiry = &t
	}
}

func (s *Service) Create(ctx context.Context, userID *string, in Input) (Output, error) {
	if s == nil || s.Q == nil || s.Pool == nil {
		return Output{}, errors.New("checkout service not configured")
	}
	if userID == nil || *userID == "" {
		return Output{}, errors.New("user is required for checkout")
	}
	if in.CartID == "" {
		return Output{}, errors.New("cartId is required")
	}
	if in.ShippingAddressID == "" {
		return Output{}, errors.New("shippingAddressId is required")
	}
	if in.ShippingService == "" {
		return Output{}, errors.New("shippingService is required")
	}
	if _, ok := allowedPaymentMethods[in.PaymentMethod]; !ok {
		return Output{}, fmt.Errorf("unsupported paymentMethod: %q", in.PaymentMethod)
	}

	tenantID, ok := tenant.FromContext(ctx)
	if !ok || tenantID == "" {
		return Output{}, errors.New("tenant is required")
	}
	tID, err := cart.ToUUID(tenantID)
	if err != nil {
		return Output{}, fmt.Errorf("invalid tenant id: %w", err)
	}
	cID, err := cart.ToUUID(in.CartID)
	if err != nil {
		return Output{}, fmt.Errorf("invalid cart id: %w", err)
	}
	uID, err := cart.ToUUID(*userID)
	if err != nil {
		return Output{}, fmt.Errorf("invalid user id: %w", err)
	}
	addrID, err := cart.ToUUID(in.ShippingAddressID)
	if err != nil {
		return Output{}, fmt.Errorf("invalid shipping address id: %w", err)
	}

	addrRow, err := s.Q.GetAddressByID(ctx, dbgen.GetAddressByIDParams{ID: addrID, UserID: uID})
	if err != nil {
		return Output{}, fmt.Errorf("shipping address not found: %w", err)
	}
	shippingAddress := toJSON(map[string]any{
		"receiverName": textVal(addrRow.ReceiverName),
		"phone":        textVal(addrRow.Phone),
		"country":      textVal(addrRow.Country),
		"province":     textVal(addrRow.Province),
		"city":         textVal(addrRow.City),
		"postalCode":   textVal(addrRow.PostalCode),
		"addressLine1": textVal(addrRow.AddressLine1),
		"addressLine2": textVal(addrRow.AddressLine2),
	})
	rate, err := s.quoteShipping(ctx, tenantID, textVal(addrRow.City), in, true)
	if err != nil {
		return Output{}, err
	}
	shippingOption := toJSON(map[string]any{
		"courier": rate.Courier,
		"service": rate.Service,
		"etd":     rate.ETD,
		"cost":    rate.Price,
	})

	var (
		order       dbgen.Order
		orderNumber string
		summary     pricing.Summary
	)
	// The transaction is retried when PostgreSQL picks it as a deadlock victim
	// so a concurrent expiry or settlement never fails the customer's checkout.
	err = txretry.Run(ctx, txretry.DefaultAttempts, func(ctx context.Context) error {
		var txErr error
		order, orderNumber, summary, txErr = s.createOrderTx(ctx, tID, cID, uID, in, rate.Price, shippingAddress, shippingOption)
		return txErr
	})
	if err != nil {
		return Output{}, err
	}

	out := Output{
		OrderID:       cart.UUIDString(order.ID),
		OrderNumber:   orderNumber,
		Status:        strings.ToLower(string(order.Status)),
		Total:         int64(summary.Total),
		Currency:      s.Currency,
		PaymentMethod: in.PaymentMethod,
		CreatedAt:     order.CreatedAt.Time,
	}

	// A provider failure leaves the order PENDING_PAYMENT with an empty
	// paymentUrl, per docs/contracts/checkout.md: the customer retries via
	// POST /payments/intent. The reserved stock is not stranded: an order
	// without a payment is expired once created_at + PAYMENT_INTENT_EXPIRES_MIN (plus
	// grace) has passed by the checkout-expiry job (internal/jobs), which
	// releases its stock.
	if s.PaymentSvc != nil {
		attachPaymentIntent(ctx, s.PaymentSvc, s.Logger, &out, int64(summary.Total), in.PaymentMethod)
	}

	if s.Events != nil {
		user, _ := s.Q.GetUserByID(ctx, uID)
		payload := map[string]any{
			"orderId":     out.OrderID,
			"orderNumber": out.OrderNumber,
			"userId":      *userID,
			"total":       summary.Total,
		}
		if user.Email != "" {
			payload["email"] = user.Email
		}
		s.Events.EmitLogged(ctx, events.TopicOrderCreated, order.ID, payload)
	}
	return out, nil
}

// createOrderTx creates the order, its items and its stock/flash-sale
// reservations in one transaction. Locks follow the global order documented in
// internal/reservation: every product_variants row in ascending variant_id
// first, then every flash_sale_items row in ascending id.
func (s *Service) createOrderTx(ctx context.Context, tID, cID, uID pgtype.UUID, in Input, shippingCost int64, shippingAddress, shippingOption []byte) (dbgen.Order, string, pricing.Summary, error) {
	var (
		zeroOrder   dbgen.Order
		zeroSummary pricing.Summary
	)
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return zeroOrder, "", zeroSummary, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	qtx := s.Q.WithTx(tx)

	cartRow, err := qtx.GetCartByID(ctx, dbgen.GetCartByIDParams{ID: cID, TenantID: tID})
	if err != nil {
		return zeroOrder, "", zeroSummary, err
	}
	if cartRow.UserID.Valid && !cart.UUIDEqual(cartRow.UserID, uID) {
		return zeroOrder, "", zeroSummary, errors.New("cart does not belong to user")
	}
	items, err := qtx.ListCartItems(ctx, cID)
	if err != nil {
		return zeroOrder, "", zeroSummary, err
	}
	if len(items) == 0 {
		return zeroOrder, "", zeroSummary, errors.New("cart is empty")
	}
	for _, it := range items {
		if !it.VariantID.Valid {
			return zeroOrder, "", zeroSummary, fmt.Errorf("product %s has no inventory variant", cart.UUIDString(it.ProductID))
		}
	}
	// A line may have been added before its product was set to draft or
	// archived: re-check every line's product inside the transaction so nothing
	// is reserved or ordered for an unavailable product.
	for _, it := range items {
		prod, err := qtx.GetProductForCart(ctx, dbgen.GetProductForCartParams{ID: it.ProductID, TenantID: tID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return zeroOrder, "", zeroSummary, err
		}
		if errors.Is(err, pgx.ErrNoRows) || prod.Status != "published" {
			return zeroOrder, "", zeroSummary, &common.AppError{
				HTTPStatus: http.StatusConflict,
				Code:       "PRODUCT_UNAVAILABLE",
				Message:    fmt.Sprintf("%s is no longer available", it.Title),
				Details:    map[string]any{"productId": cart.UUIDString(it.ProductID), "slug": it.Slug},
			}
		}
	}
	pricingItems := make([]pricing.Item, 0, len(items))
	for _, it := range items {
		pricingItems = append(pricingItems, pricing.Item{Qty: int(it.Qty), UnitPrice: pricing.Money(it.UnitPrice)})
	}
	var discount int64
	if cartRow.AppliedVoucherCode.Valid && cartRow.AppliedVoucherCode.String != "" && s.CartSvc != nil {
		discount, _, err = s.CartSvc.EvaluateVoucher(ctx, cID, cartRow.AppliedVoucherCode.String)
		if err != nil {
			discount = 0
		}
	}
	summary := pricing.Compute(pricingItems, pricing.Money(discount), s.TaxBps, pricing.Money(shippingCost))
	// No payment provider accepts an intent for 0, so such an order could
	// never be paid: refuse it before any row is written.
	if summary.Total <= 0 {
		return zeroOrder, "", zeroSummary, errOrderTotalNotPayable(summary.Total)
	}

	orderNumber, err := nextOrderNumber(ctx, qtx, time.Now().UTC())
	if err != nil {
		return zeroOrder, "", zeroSummary, err
	}

	order, err := qtx.CreateOrder(ctx, dbgen.CreateOrderParams{
		UserID:             uID,
		CartID:             cID,
		Status:             "PENDING_PAYMENT",
		Currency:           s.Currency,
		PricingSubtotal:    summary.Subtotal,
		PricingDiscount:    summary.Discount,
		PricingTax:         summary.Tax,
		PricingShipping:    summary.Shipping,
		PricingTotal:       summary.Total,
		ShippingAddress:    shippingAddress,
		ShippingOption:     shippingOption,
		Notes:              toNullableText(in.Notes),
		AppliedVoucherCode: cartRow.AppliedVoucherCode,
		TenantID:           tID,
		OrderNumber:        pgtype.Text{String: orderNumber, Valid: true},
	})
	if err != nil {
		return zeroOrder, "", zeroSummary, err
	}
	for _, it := range items {
		if err := qtx.CreateOrderItem(ctx, dbgen.CreateOrderItemParams{
			OrderID:   order.ID,
			ProductID: it.ProductID,
			VariantID: it.VariantID,
			Title:     it.Title,
			Slug:      it.Slug,
			Qty:       it.Qty,
			UnitPrice: it.UnitPrice,
			Subtotal:  it.Subtotal,
		}); err != nil {
			return zeroOrder, "", zeroSummary, err
		}
	}

	reservationTTL := s.InventoryReservationTTL
	if reservationTTL <= 0 {
		reservationTTL = 15 * time.Minute
	}
	reservationExpiry := time.Now().Add(reservationTTL)
	byVariant := sortedByVariant(items)
	for _, it := range byVariant {
		if _, err := qtx.ReserveVariantStock(ctx, dbgen.ReserveVariantStockParams{ID: it.VariantID, Qty: it.Qty}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return zeroOrder, "", zeroSummary, fmt.Errorf("insufficient stock for %s", it.Title)
			}
			return zeroOrder, "", zeroSummary, err
		}
		if _, err := qtx.CreateInventoryReservation(ctx, dbgen.CreateInventoryReservationParams{
			TenantID:  tID,
			OrderID:   order.ID,
			ProductID: it.ProductID,
			VariantID: it.VariantID,
			Qty:       it.Qty,
			ExpiresAt: pgtype.Timestamptz{Time: reservationExpiry, Valid: true},
		}); err != nil {
			return zeroOrder, "", zeroSummary, err
		}
	}

	var campaignIDs, productIDs []pgtype.UUID
	for _, it := range byVariant {
		if it.CampaignID.Valid {
			campaignIDs = append(campaignIDs, it.CampaignID)
			productIDs = append(productIDs, it.ProductID)
		}
	}
	if len(campaignIDs) > 0 {
		if _, err := qtx.LockFlashSaleItemsForCampaignProducts(ctx, dbgen.LockFlashSaleItemsForCampaignProductsParams{
			CampaignIds: campaignIDs,
			ProductIds:  productIDs,
		}); err != nil {
			return zeroOrder, "", zeroSummary, err
		}
	}
	for _, it := range byVariant {
		if !it.CampaignID.Valid {
			continue
		}
		if _, err := qtx.ReserveFlashSaleItem(ctx, dbgen.ReserveFlashSaleItemParams{
			OrderID:    order.ID,
			CampaignID: it.CampaignID,
			ProductID:  it.ProductID,
			TenantID:   tID,
			Qty:        it.Qty,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return zeroOrder, "", zeroSummary, fmt.Errorf("flash sale stock unavailable for %s", it.Title)
			}
			return zeroOrder, "", zeroSummary, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return zeroOrder, "", zeroSummary, err
	}
	return order, orderNumber, summary, nil
}

// sortedByVariant returns the cart items ordered by variant id (bytewise, the
// same order PostgreSQL uses for uuid), so stock rows are locked in ascending
// variant_id like every release path.
func sortedByVariant(items []dbgen.ListCartItemsRow) []dbgen.ListCartItemsRow {
	out := append([]dbgen.ListCartItemsRow(nil), items...)
	sort.SliceStable(out, func(i, j int) bool {
		return bytes.Compare(out[i].VariantID.Bytes[:], out[j].VariantID.Bytes[:]) < 0
	})
	return out
}

// CreateDraft computes a checkout preview for the review step. It deliberately
// persists nothing: a draft is what the shopper sees before committing, and the
// order_status enum has no DRAFT member to park a half-finished order in.
func (s *Service) CreateDraft(ctx context.Context, userID *string, in Input) (DraftOutput, error) {
	if s == nil || s.Q == nil {
		return DraftOutput{}, errors.New("checkout service not configured")
	}
	if userID == nil || *userID == "" {
		return DraftOutput{}, errors.New("user is required for checkout draft")
	}
	if in.CartID == "" {
		return DraftOutput{}, errors.New("cartId is required")
	}
	if in.ShippingAddressID == "" {
		return DraftOutput{}, errors.New("shippingAddressId is required")
	}
	if in.ShippingService == "" {
		return DraftOutput{}, errors.New("shippingService is required")
	}
	// paymentMethod is optional at draft time — the shopper may still be choosing.
	if in.PaymentMethod != "" {
		if _, ok := allowedPaymentMethods[in.PaymentMethod]; !ok {
			return DraftOutput{}, fmt.Errorf("unsupported paymentMethod: %q", in.PaymentMethod)
		}
	}
	tenantID, ok := tenant.FromContext(ctx)
	if !ok || tenantID == "" {
		return DraftOutput{}, errors.New("tenant is required")
	}
	tID, err := cart.ToUUID(tenantID)
	if err != nil {
		return DraftOutput{}, fmt.Errorf("invalid tenant id: %w", err)
	}

	cID, err := cart.ToUUID(in.CartID)
	if err != nil {
		return DraftOutput{}, fmt.Errorf("invalid cart id: %w", err)
	}
	uID, err := cart.ToUUID(*userID)
	if err != nil {
		return DraftOutput{}, fmt.Errorf("invalid user id: %w", err)
	}
	addrID, err := cart.ToUUID(in.ShippingAddressID)
	if err != nil {
		return DraftOutput{}, fmt.Errorf("invalid shipping address id: %w", err)
	}

	addrRow, err := s.Q.GetAddressByID(ctx, dbgen.GetAddressByIDParams{ID: addrID, UserID: uID})
	if err != nil {
		return DraftOutput{}, fmt.Errorf("shipping address not found: %w", err)
	}
	// The draft never refuses a differing shippingCost: it is how the
	// storefront learns the current price.
	rate, err := s.quoteShipping(ctx, tenantID, textVal(addrRow.City), in, false)
	if err != nil {
		return DraftOutput{}, err
	}

	cartRow, err := s.Q.GetCartByID(ctx, dbgen.GetCartByIDParams{ID: cID, TenantID: tID})
	if err != nil {
		return DraftOutput{}, err
	}
	if cartRow.UserID.Valid && !cart.UUIDEqual(cartRow.UserID, uID) {
		return DraftOutput{}, errors.New("cart does not belong to user")
	}
	items, err := s.Q.ListCartItems(ctx, cID)
	if err != nil {
		return DraftOutput{}, err
	}
	if len(items) == 0 {
		return DraftOutput{}, errors.New("cart is empty")
	}

	pricingItems := make([]pricing.Item, 0, len(items))
	for _, it := range items {
		pricingItems = append(pricingItems, pricing.Item{Qty: int(it.Qty), UnitPrice: pricing.Money(it.UnitPrice)})
	}
	var discount int64
	if cartRow.AppliedVoucherCode.Valid && cartRow.AppliedVoucherCode.String != "" && s.CartSvc != nil {
		discount, _, err = s.CartSvc.EvaluateVoucher(ctx, cID, cartRow.AppliedVoucherCode.String)
		if err != nil {
			discount = 0
		}
	}
	// A total of 0 or less is still returned (Create refuses it with
	// ORDER_TOTAL_NOT_PAYABLE), so the storefront can explain why.
	summary := pricing.Compute(pricingItems, pricing.Money(discount), s.TaxBps, pricing.Money(rate.Price))

	return DraftOutput{
		CartID: in.CartID,
		Address: DraftAddress{
			ReceiverName: textVal(addrRow.ReceiverName),
			Phone:        textVal(addrRow.Phone),
			AddressLine1: textVal(addrRow.AddressLine1),
			AddressLine2: textVal(addrRow.AddressLine2),
			City:         textVal(addrRow.City),
			Province:     textVal(addrRow.Province),
			PostalCode:   textVal(addrRow.PostalCode),
			Country:      textVal(addrRow.Country),
		},
		ShippingOption: DraftShippingOption{
			ID:      in.ShippingService,
			Courier: rate.Courier,
			Service: rate.Service,
			ETD:     rate.ETD,
			Cost:    rate.Price,
		},
		PaymentMethod: in.PaymentMethod,
		Notes:         derefString(in.Notes),
		Totals: DraftTotals{
			Subtotal: int64(summary.Subtotal),
			Discount: int64(summary.Discount),
			Tax:      int64(summary.Tax),
			Shipping: int64(summary.Shipping),
			Total:    int64(summary.Total),
		},
	}, nil
}

// quoteShipping prices in.ShippingService for the address city through the
// server Quoter and maps its failures to API errors: an unknown courier or
// service, or an id without a courier prefix, is 400 SHIPPING_SERVICE_INVALID;
// any provider failure is 502 SHIPPING_UNAVAILABLE (retryable), never a
// fallback to the client's value. With checkExpected, a supplied
// in.ShippingCost that differs from the quote is 409 SHIPPING_COST_CHANGED.
func (s *Service) quoteShipping(ctx context.Context, tenantID, city string, in Input, checkExpected bool) (shipping.Rate, error) {
	if s.Shipping == nil {
		return shipping.Rate{}, &common.AppError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "UNAVAILABLE",
			Message:    "shipping provider not configured",
		}
	}
	rate, err := s.Shipping.Resolve(ctx, tenantID, city, in.ShippingService)
	if err != nil {
		var invalid *shipping.InvalidServiceError
		switch {
		case errors.As(err, &invalid):
			return shipping.Rate{}, &common.AppError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "SHIPPING_SERVICE_INVALID",
				Message:    invalid.Error(),
				Details:    map[string]any{"shippingService": in.ShippingService},
			}
		case errors.Is(err, shipping.ErrMissingDestination):
			return shipping.Rate{}, &common.AppError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "BAD_REQUEST",
				Message:    "shipping address has no city",
			}
		default:
			if s.Logger != nil {
				s.Logger.Warn().Err(err).Str("shippingService", in.ShippingService).Msg("checkout: shipping quote failed")
			}
			return shipping.Rate{}, &common.AppError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "SHIPPING_UNAVAILABLE",
				Message:    "shipping rates are unavailable, please retry",
				Details:    map[string]any{"retryable": true},
			}
		}
	}
	if checkExpected && in.ShippingCost != nil && *in.ShippingCost != rate.Price {
		return shipping.Rate{}, &common.AppError{
			HTTPStatus: http.StatusConflict,
			Code:       "SHIPPING_COST_CHANGED",
			Message:    "shipping cost has changed",
			Details:    map[string]any{"expected": *in.ShippingCost, "actual": rate.Price},
		}
	}
	return rate, nil
}

// errOrderTotalNotPayable is returned by Create when the computed total is 0
// or less (decision 18 of the money-path plan).
func errOrderTotalNotPayable(total pricing.Money) error {
	return &common.AppError{
		HTTPStatus: http.StatusConflict,
		Code:       "ORDER_TOTAL_NOT_PAYABLE",
		Message:    "order total must be greater than zero",
		Details:    map[string]any{"total": int64(total)},
	}
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// nextOrderNumber allocates a per-day sequence (ORD-YYYYMMDD-NNN) within the
// current transaction. The count is scoped to the UTC day window; a unique
// partial index in the migration surfaces the rare concurrent-collision case.
func nextOrderNumber(ctx context.Context, qtx *dbgen.Queries, now time.Time) (string, error) {
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	endOfDay := startOfDay.Add(24 * time.Hour)
	count, err := qtx.CountOrdersForDay(ctx, dbgen.CountOrdersForDayParams{
		StartAt: pgtype.Timestamptz{Time: startOfDay, Valid: true},
		EndAt:   pgtype.Timestamptz{Time: endOfDay, Valid: true},
	})
	if err != nil {
		return "", fmt.Errorf("count orders for day: %w", err)
	}
	return formatOrderNumber(startOfDay, count), nil
}

// formatOrderNumber renders the contract's ORD-YYYYMMDD-NNN sequence for the
// given UTC day and zero-based same-day count.
func formatOrderNumber(day time.Time, count int64) string {
	return fmt.Sprintf("ORD-%s-%03d", day.Format("20060102"), count+1)
}

func toJSON(v any) []byte {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

func toNullableText(v *string) pgtype.Text {
	if v == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *v, Valid: true}
}

func textVal(t pgtype.Text) string {
	if !t.Valid {
		return ""
	}
	return t.String
}
