package cart

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// ErrNotFound indicates the requested cart could not be located.
var ErrNotFound = errors.New("cart not found")

// ErrInvalidInput is returned when the provided payload is invalid.
var ErrInvalidInput = errors.New("invalid input")

// Service encapsulates cart domain operations.
type Service struct {
	Q                          *dbgen.Queries
	TTL                        time.Duration
	Now                        func() time.Time
	VoucherPerUserLimitDefault int
	DefaultTenantID            pgtype.UUID
	Pool                       *pgxpool.Pool
}

func (s *Service) resolveTenant(ctx context.Context) pgtype.UUID {
	if tID, ok := tenant.FromContext(ctx); ok {
		if id, err := toUUID(tID); err == nil {
			return id
		}
	}
	return s.DefaultTenantID
}

func (s *Service) ttl() time.Duration {
	if s == nil || s.TTL <= 0 {
		return 7 * 24 * time.Hour
	}
	return s.TTL
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// EnsureCart loads or creates a cart for the provided identifiers.
func (s *Service) EnsureCart(ctx context.Context, userID *string, anonID *string) (dbgen.Cart, error) {
	if s == nil || s.Q == nil {
		return dbgen.Cart{}, errors.New("cart service not configured")
	}
	var cart dbgen.Cart
	ttl := s.ttl()
	expires := pgtype.Timestamptz{Time: s.now().Add(ttl), Valid: true}

	if userID != nil && *userID != "" {
		uid, err := toUUID(*userID)
		if err != nil {
			return dbgen.Cart{}, fmt.Errorf("parse user id: %w", err)
		}
		row, err := s.Q.GetActiveCartByUser(ctx, dbgen.GetActiveCartByUserParams{UserID: uid, TenantID: s.resolveTenant(ctx)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				tID := s.resolveTenant(ctx)
				row, err := s.Q.CreateCart(ctx, dbgen.CreateCartParams{
					UserID:    uid,
					AnonID:    pgtype.Text{},
					ExpiresAt: expires,
					TenantID:  tID,
				})
				if err != nil {
					return dbgen.Cart{}, err
				}
				cart = dbgen.Cart{
					ID:                 row.ID,
					UserID:             row.UserID,
					AnonID:             row.AnonID,
					AppliedVoucherCode: row.AppliedVoucherCode,
					CreatedAt:          row.CreatedAt,
					UpdatedAt:          row.UpdatedAt,
					ExpiresAt:          row.ExpiresAt,
					TenantID:           row.TenantID,
				}
				return cart, nil
			}
			return dbgen.Cart{}, err
		}
		cart = dbgen.Cart{
			ID:                 row.ID,
			UserID:             row.UserID,
			AnonID:             row.AnonID,
			AppliedVoucherCode: row.AppliedVoucherCode,
			CreatedAt:          row.CreatedAt,
			UpdatedAt:          row.UpdatedAt,
			ExpiresAt:          row.ExpiresAt,
			TenantID:           row.TenantID,
		}
		_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cart.ID, ExpiresAt: expires})
		return cart, nil
	}

	if anonID != nil && *anonID != "" {
		row, err := s.Q.GetActiveCartByAnon(ctx, dbgen.GetActiveCartByAnonParams{AnonID: pgtype.Text{String: *anonID, Valid: true}, TenantID: s.resolveTenant(ctx)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				tID := s.resolveTenant(ctx)
				row, err := s.Q.CreateCart(ctx, dbgen.CreateCartParams{
					UserID:    pgtype.UUID{},
					AnonID:    pgtype.Text{String: *anonID, Valid: true},
					ExpiresAt: expires,
					TenantID:  tID,
				})
				if err != nil {
					return dbgen.Cart{}, err
				}
				cart = dbgen.Cart{
					ID:                 row.ID,
					UserID:             row.UserID,
					AnonID:             row.AnonID,
					AppliedVoucherCode: row.AppliedVoucherCode,
					CreatedAt:          row.CreatedAt,
					UpdatedAt:          row.UpdatedAt,
					ExpiresAt:          row.ExpiresAt,
					TenantID:           row.TenantID,
				}
				return cart, nil
			}
			return dbgen.Cart{}, err
		}
		cart = dbgen.Cart{
			ID:                 row.ID,
			UserID:             row.UserID,
			AnonID:             row.AnonID,
			AppliedVoucherCode: row.AppliedVoucherCode,
			CreatedAt:          row.CreatedAt,
			UpdatedAt:          row.UpdatedAt,
			ExpiresAt:          row.ExpiresAt,
			TenantID:           row.TenantID,
		}
		_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cart.ID, ExpiresAt: expires})
		return cart, nil
	}

	return dbgen.Cart{}, ErrInvalidInput
}

// AddItem inserts or increments a cart item.
func (s *Service) AddItem(ctx context.Context, cartID string, productID string, variantID *string, qty int) error {
	return s.addItem(ctx, cartID, productID, variantID, qty, pgtype.UUID{})
}

// AddItemWithCampaign validates a flash-sale campaign on the server and keeps
// the campaign price attached to the cart line for checkout.
func (s *Service) AddItemWithCampaign(ctx context.Context, cartID string, productID string, variantID *string, qty int, campaignID string) error {
	id, err := toUUID(campaignID)
	if err != nil {
		return fmt.Errorf("parse campaign id: %w", err)
	}
	return s.addItem(ctx, cartID, productID, variantID, qty, id)
}

func (s *Service) addItem(ctx context.Context, cartID string, productID string, variantID *string, qty int, campaignID pgtype.UUID) error {
	if s == nil || s.Q == nil {
		return errors.New("cart service not configured")
	}
	if qty <= 0 {
		return fmt.Errorf("qty must be positive: %w", ErrInvalidInput)
	}
	cID, err := toUUID(cartID)
	if err != nil {
		return fmt.Errorf("parse cart id: %w", err)
	}
	pID, err := toUUID(productID)
	if err != nil {
		return fmt.Errorf("parse product id: %w", err)
	}
	var vID pgtype.UUID
	if variantID != nil && *variantID != "" {
		vID, err = toUUID(*variantID)
		if err != nil {
			return fmt.Errorf("parse variant id: %w", err)
		}
	}

	expires := pgtype.Timestamptz{Time: s.now().Add(s.ttl()), Valid: true}
	item, err := s.Q.FindCartItemByProductVariant(ctx, dbgen.FindCartItemByProductVariantParams{
		CartID:     cID,
		ProductID:  pID,
		VariantID:  vID,
		CampaignID: campaignID,
	})
	if err == nil {
		newQty := item.Qty + int32(qty)
		if item.CampaignID.Valid {
			if _, stockErr := s.flashSalePrice(ctx, item.CampaignID, item.ProductID, int(newQty)); stockErr != nil {
				return stockErr
			}
		}
		if item.VariantID.Valid {
			variant, stockErr := s.Q.GetVariantForCart(ctx, dbgen.GetVariantForCartParams{ID: item.VariantID, TenantID: s.resolveTenant(ctx)})
			if stockErr != nil {
				return stockErr
			}
			if int32(variant.Stock) < newQty {
				return fmt.Errorf("requested quantity exceeds available stock: %w", ErrInvalidInput)
			}
		} else {
			product, stockErr := s.Q.GetProductForCart(ctx, dbgen.GetProductForCartParams{ID: item.ProductID, TenantID: s.resolveTenant(ctx)})
			if stockErr != nil {
				return stockErr
			}
			if !product.InStock {
				return fmt.Errorf("product out of stock: %w", ErrInvalidInput)
			}
		}
		newSubtotal := int64(newQty) * item.UnitPrice
		if _, err := s.Q.UpdateCartItemQty(ctx, dbgen.UpdateCartItemQtyParams{ID: item.ID, Qty: newQty, Subtotal: newSubtotal}); err != nil {
			return err
		}
		_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cID, ExpiresAt: expires})
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	product, err := s.Q.GetProductForCart(ctx, dbgen.GetProductForCartParams{ID: pID, TenantID: s.resolveTenant(ctx)})
	if err != nil {
		return err
	}
	// Draft and archived products cannot be bought. GetProductForCart stays
	// unfiltered because existing lines (qty updates, voucher eligibility) must
	// still resolve; checkout re-checks the status of every line.
	if product.Status != "published" {
		return fmt.Errorf("product is not available: %w", ErrInvalidInput)
	}
	unitPrice := product.Price
	if campaignID.Valid {
		campaignPrice, err := s.flashSalePrice(ctx, campaignID, pID, qty)
		if err != nil {
			return err
		}
		unitPrice = campaignPrice
	}
	if vID.Valid {
		variant, err := s.Q.GetVariantForCart(ctx, dbgen.GetVariantForCartParams{ID: vID, TenantID: s.resolveTenant(ctx)})
		if err != nil {
			return err
		}
		if !uuidEqual(variant.ProductID, pID) {
			return fmt.Errorf("variant does not belong to product: %w", ErrInvalidInput)
		}
		if !campaignID.Valid {
			unitPrice = variant.Price
		}
		if variant.Stock < int32(qty) {
			return fmt.Errorf("variant out of stock: %w", ErrInvalidInput)
		}
	} else if !product.InStock {
		return fmt.Errorf("product out of stock: %w", ErrInvalidInput)
	}
	if unitPrice < 0 {
		unitPrice = 0
	}
	subtotal := int64(qty) * unitPrice
	if subtotal < 0 {
		subtotal = 0
	}
	if _, err := s.Q.CreateCartItem(ctx, dbgen.CreateCartItemParams{
		CartID:     cID,
		ProductID:  pID,
		VariantID:  vID,
		CampaignID: campaignID,
		Title:      product.Title,
		Slug:       product.Slug,
		Qty:        int32(qty),
		UnitPrice:  unitPrice,
		Subtotal:   subtotal,
	}); err != nil {
		return err
	}
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cID, ExpiresAt: expires})
	return nil
}

func (s *Service) flashSalePrice(ctx context.Context, campaignID, productID pgtype.UUID, qty int) (int64, error) {
	if s.Pool == nil {
		return 0, errors.New("flash-sale pricing is not configured")
	}
	var salePrice int64
	var stockLimit pgtype.Int4
	var soldCount int32
	err := s.Pool.QueryRow(ctx, `SELECT i.sale_price,i.stock_limit,i.sold_count FROM flash_sale_items i JOIN flash_sale_campaigns c ON c.id=i.campaign_id WHERE i.campaign_id=$1 AND i.product_id=$2 AND c.tenant_id=$3 AND c.status IN ('SCHEDULED','ACTIVE') AND c.starts_at <= now() AND c.ends_at > now()`, campaignID, productID, s.resolveTenant(ctx)).Scan(&salePrice, &stockLimit, &soldCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("flash sale is no longer active: %w", ErrInvalidInput)
	}
	if err != nil {
		return 0, err
	}
	if stockLimit.Valid && soldCount+int32(qty) > stockLimit.Int32 {
		return 0, fmt.Errorf("flash sale stock is unavailable: %w", ErrInvalidInput)
	}
	return salePrice, nil
}

// UpdateQty updates the quantity for a cart item.
func (s *Service) UpdateQty(ctx context.Context, itemID string, qty int) error {
	if s == nil || s.Q == nil {
		return errors.New("cart service not configured")
	}
	if qty <= 0 {
		return fmt.Errorf("qty must be positive: %w", ErrInvalidInput)
	}
	id, err := toUUID(itemID)
	if err != nil {
		return fmt.Errorf("parse item id: %w", err)
	}
	item, err := s.Q.GetCartItemByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if item.CampaignID.Valid {
		if _, err := s.flashSalePrice(ctx, item.CampaignID, item.ProductID, qty); err != nil {
			return err
		}
	}
	if item.VariantID.Valid {
		variant, stockErr := s.Q.GetVariantForCart(ctx, dbgen.GetVariantForCartParams{ID: item.VariantID, TenantID: s.resolveTenant(ctx)})
		if stockErr != nil {
			return stockErr
		}
		if variant.Stock < int32(qty) {
			return fmt.Errorf("requested quantity exceeds available stock: %w", ErrInvalidInput)
		}
	} else {
		product, stockErr := s.Q.GetProductForCart(ctx, dbgen.GetProductForCartParams{ID: item.ProductID, TenantID: s.resolveTenant(ctx)})
		if stockErr != nil {
			return stockErr
		}
		if !product.InStock {
			return fmt.Errorf("product out of stock: %w", ErrInvalidInput)
		}
	}
	newSubtotal := int64(qty) * item.UnitPrice
	_, err = s.Q.UpdateCartItemQty(ctx, dbgen.UpdateCartItemQtyParams{ID: item.ID, Qty: int32(qty), Subtotal: newSubtotal})
	if err != nil {
		return err
	}
	expires := pgtype.Timestamptz{Time: s.now().Add(s.ttl()), Valid: true}
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: item.CartID, ExpiresAt: expires})
	return nil
}

// RemoveItem deletes a cart item.
func (s *Service) RemoveItem(ctx context.Context, cartID string, itemID string) error {
	if s == nil || s.Q == nil {
		return errors.New("cart service not configured")
	}
	cID, err := toUUID(cartID)
	if err != nil {
		return fmt.Errorf("parse cart id: %w", err)
	}
	iID, err := toUUID(itemID)
	if err != nil {
		return fmt.Errorf("parse item id: %w", err)
	}
	if err := s.Q.DeleteCartItem(ctx, dbgen.DeleteCartItemParams{ID: iID, CartID: cID}); err != nil {
		return err
	}
	expires := pgtype.Timestamptz{Time: s.now().Add(s.ttl()), Valid: true}
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cID, ExpiresAt: expires})
	return nil
}

// ApplyVoucher validates and attaches a voucher to the cart returning the applied discount amount.
func (s *Service) ApplyVoucher(ctx context.Context, cartID string, code string) (int64, error) {
	if s == nil || s.Q == nil {
		return 0, errors.New("cart service not configured")
	}
	if code == "" {
		return 0, fmt.Errorf("voucher code required: %w", ErrInvalidInput)
	}
	cID, err := toUUID(cartID)
	if err != nil {
		return 0, fmt.Errorf("parse cart id: %w", err)
	}
	row, err := s.Q.GetCartByID(ctx, dbgen.GetCartByIDParams{ID: cID, TenantID: s.resolveTenant(ctx)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	cart := dbgen.Cart{
		ID:                 row.ID,
		UserID:             row.UserID,
		AnonID:             row.AnonID,
		AppliedVoucherCode: row.AppliedVoucherCode,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
		ExpiresAt:          row.ExpiresAt,
	}
	discount, voucher, err := s.evaluateVoucher(ctx, cart, code)
	if err != nil {
		return 0, err
	}
	if err := s.Q.UpdateCartVoucher(ctx, dbgen.UpdateCartVoucherParams{ID: cart.ID, AppliedVoucherCode: pgtype.Text{String: voucher.Code, Valid: true}}); err != nil {
		return 0, err
	}
	expires := pgtype.Timestamptz{Time: s.now().Add(s.ttl()), Valid: true}
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cart.ID, ExpiresAt: expires})
	return discount, nil
}

// RemoveVoucher clears an applied voucher.
func (s *Service) RemoveVoucher(ctx context.Context, cartID string) error {
	if s == nil || s.Q == nil {
		return errors.New("cart service not configured")
	}
	cID, err := toUUID(cartID)
	if err != nil {
		return fmt.Errorf("parse cart id: %w", err)
	}
	if err := s.Q.UpdateCartVoucher(ctx, dbgen.UpdateCartVoucherParams{ID: cID, AppliedVoucherCode: pgtype.Text{}}); err != nil {
		return err
	}
	expires := pgtype.Timestamptz{Time: s.now().Add(s.ttl()), Valid: true}
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: cID, ExpiresAt: expires})
	return nil
}

// Merge moves guest cart items into the user's active cart returning the resulting cart identifier.
func (s *Service) Merge(ctx context.Context, guestCartID string, userID string) (string, error) {
	if s == nil || s.Q == nil {
		return "", errors.New("cart service not configured")
	}
	gID, err := toUUID(guestCartID)
	if err != nil {
		return "", fmt.Errorf("parse guest cart id: %w", err)
	}
	uID, err := toUUID(userID)
	if err != nil {
		return "", fmt.Errorf("parse user id: %w", err)
	}
	guestCart, err := s.Q.GetCartByID(ctx, dbgen.GetCartByIDParams{ID: gID, TenantID: s.resolveTenant(ctx)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	userIDCopy := userID
	userCart, err := s.EnsureCart(ctx, &userIDCopy, nil)
	if err != nil {
		return "", err
	}
	guestItems, err := s.Q.ListCartItems(ctx, gID)
	if err != nil {
		return "", err
	}
	for _, item := range guestItems {
		existing, err := s.Q.FindCartItemByProductVariant(ctx, dbgen.FindCartItemByProductVariantParams{
			CartID:     userCart.ID,
			ProductID:  item.ProductID,
			VariantID:  item.VariantID,
			CampaignID: item.CampaignID,
		})
		if err == nil {
			if existing.Qty < item.Qty {
				_, err = s.Q.UpdateCartItemQty(ctx, dbgen.UpdateCartItemQtyParams{ID: existing.ID, Qty: item.Qty, Subtotal: int64(item.Qty) * existing.UnitPrice})
				if err != nil {
					return "", err
				}
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if _, err := s.Q.CreateCartItem(ctx, dbgen.CreateCartItemParams{
			CartID:     userCart.ID,
			ProductID:  item.ProductID,
			VariantID:  item.VariantID,
			CampaignID: item.CampaignID,
			Title:      item.Title,
			Slug:       item.Slug,
			Qty:        item.Qty,
			UnitPrice:  item.UnitPrice,
			Subtotal:   item.Subtotal,
		}); err != nil {
			return "", err
		}
	}
	expires := pgtype.Timestamptz{Time: s.now().Add(s.ttl()), Valid: true}
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: userCart.ID, ExpiresAt: expires})
	_ = s.Q.TouchCart(ctx, dbgen.TouchCartParams{ID: guestCart.ID, ExpiresAt: pgtype.Timestamptz{Time: s.now(), Valid: true}})
	_ = s.Q.UpdateCartVoucher(ctx, dbgen.UpdateCartVoucherParams{ID: guestCart.ID, AppliedVoucherCode: pgtype.Text{}})
	_ = s.Q.TransferCartToUser(ctx, dbgen.TransferCartToUserParams{ID: guestCart.ID, UserID: uID})
	return uuidString(userCart.ID), nil
}

// itemEligible reports whether a cart line falls within a voucher's product,
// category or brand restrictions. It takes the product id rather than a row
// struct so it does not bind to whichever query produced the line.
func (s *Service) itemEligible(ctx context.Context, productID pgtype.UUID, voucher dbgen.Voucher) (bool, error) {
	if len(voucher.ProductIds) == 0 && len(voucher.CategoryIds) == 0 && len(voucher.BrandIds) == 0 {
		return true, nil
	}
	product, err := s.Q.GetProductForCart(ctx, dbgen.GetProductForCartParams{ID: productID, TenantID: s.resolveTenant(ctx)})
	if err != nil {
		return false, err
	}
	if len(voucher.ProductIds) > 0 {
		for _, el := range voucher.ProductIds {
			if uuidEqual(el, productID) {
				return true, nil
			}
		}
	}
	if len(voucher.CategoryIds) > 0 && product.CategoryID.Valid {
		for _, el := range voucher.CategoryIds {
			if uuidEqual(el, product.CategoryID) {
				return true, nil
			}
		}
	}
	if len(voucher.BrandIds) > 0 && product.BrandID.Valid {
		for _, el := range voucher.BrandIds {
			if uuidEqual(el, product.BrandID) {
				return true, nil
			}
		}
	}
	return false, nil
}

// errVoucherNotFound is returned for unknown codes and for codes owned by
// another tenant alike, so the two cases are indistinguishable to callers.
// It is a 400 VOUCHER_INVALID, the code the cart contract documents for an
// unknown voucher.
var errVoucherNotFound = common.NewAppError("VOUCHER_INVALID", "voucher tidak ditemukan", http.StatusBadRequest, nil)

func (s *Service) evaluateVoucher(ctx context.Context, cart dbgen.Cart, code string) (int64, dbgen.Voucher, error) {
	if code == "" {
		return 0, dbgen.Voucher{}, fmt.Errorf("voucher code required: %w", ErrInvalidInput)
	}
	items, subtotal, err := s.loadCartItems(ctx, cart.ID)
	if err != nil {
		return 0, dbgen.Voucher{}, err
	}
	// Voucher codes are unique per tenant, so the code is resolved within this
	// tenant only: another tenant's voucher with the same code reads exactly
	// like an unknown code and never discounts this tenant's goods.
	voucher, err := s.Q.GetVoucherByCode(ctx, dbgen.GetVoucherByCodeParams{TenantID: s.resolveTenant(ctx), Code: code})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, dbgen.Voucher{}, errVoucherNotFound
		}
		return 0, dbgen.Voucher{}, err
	}
	now := s.now()
	if voucher.ValidFrom.Valid && voucher.ValidFrom.Time.After(now) {
		return 0, dbgen.Voucher{}, fmt.Errorf("voucher not active: %w", ErrInvalidInput)
	}
	if voucher.ValidTo.Valid && voucher.ValidTo.Time.Before(now) {
		return 0, dbgen.Voucher{}, fmt.Errorf("voucher expired: %w", ErrInvalidInput)
	}
	if voucher.UsageLimit.Valid && voucher.UsedCount >= voucher.UsageLimit.Int32 {
		return 0, dbgen.Voucher{}, fmt.Errorf("voucher usage exceeded: %w", ErrInvalidInput)
	}
	limit := int32(s.VoucherPerUserLimitDefault)
	if voucher.PerUserLimit.Valid {
		limit = voucher.PerUserLimit.Int32
	}
	if limit > 0 && cart.UserID.Valid {
		used, err := s.Q.CountVoucherUsageByUser(ctx, dbgen.CountVoucherUsageByUserParams{VoucherID: voucher.ID, UserID: cart.UserID})
		if err != nil {
			return 0, dbgen.Voucher{}, err
		}
		if int32(used) >= limit {
			return 0, dbgen.Voucher{}, fmt.Errorf("voucher usage exceeded: %w", ErrInvalidInput)
		}
	}
	if subtotal < voucher.MinSpend {
		return 0, dbgen.Voucher{}, fmt.Errorf("minimum spend not met: %w", ErrInvalidInput)
	}

	eligible := subtotal
	hasScope := len(voucher.ProductIds) > 0 || len(voucher.CategoryIds) > 0
	hasBrandScope := len(voucher.BrandIds) > 0
	if hasScope || hasBrandScope {
		eligible = 0
		for _, it := range items {
			allowed, err := s.itemEligible(ctx, it.ProductID, voucher)
			if err != nil {
				return 0, dbgen.Voucher{}, err
			}
			if allowed {
				eligible += it.Subtotal
			}
		}
		if eligible == 0 {
			return 0, dbgen.Voucher{}, fmt.Errorf("voucher not applicable: %w", ErrInvalidInput)
		}
	}

	var discount int64
	switch voucher.Kind {
	case dbgen.DiscountKindPercent:
		if !voucher.PercentBps.Valid || voucher.PercentBps.Int32 <= 0 {
			return 0, dbgen.Voucher{}, fmt.Errorf("invalid percent voucher: %w", ErrInvalidInput)
		}
		discount = (eligible * int64(voucher.PercentBps.Int32)) / 10000
	default:
		discount = voucher.Value
	}
	if discount > eligible {
		discount = eligible
	}
	if discount < 0 {
		discount = 0
	}
	return discount, voucher, nil
}

func (s *Service) loadCartItems(ctx context.Context, cartID pgtype.UUID) ([]dbgen.ListCartItemsRow, int64, error) {
	items, err := s.Q.ListCartItems(ctx, cartID)
	if err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, 0, fmt.Errorf("cart empty: %w", ErrInvalidInput)
	}
	var subtotal int64
	for _, it := range items {
		subtotal += it.Subtotal
	}
	return items, subtotal, nil
}

func toUUID(value string) (pgtype.UUID, error) {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return pgtype.UUID{}, err
	}
	return pgtype.UUID{Bytes: parsed, Valid: true}, nil
}

func uuidString(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}

// ToUUID converts a string representation of a UUID into pgtype.UUID.
func ToUUID(value string) (pgtype.UUID, error) {
	return toUUID(value)
}

// UUIDString converts a pgtype.UUID into a canonical string.
func UUIDString(id pgtype.UUID) string {
	return uuidString(id)
}

// UUIDEqual reports whether two UUID values are both valid and identical.
func UUIDEqual(a, b pgtype.UUID) bool {
	return uuidEqual(a, b)
}

// EvaluateVoucher exposes voucher calculation for other services without mutating state.
func (s *Service) EvaluateVoucher(ctx context.Context, cartID pgtype.UUID, code string) (int64, dbgen.Voucher, error) {
	if s == nil {
		return 0, dbgen.Voucher{}, errors.New("cart service not configured")
	}
	row, err := s.Q.GetCartByID(ctx, dbgen.GetCartByIDParams{ID: cartID, TenantID: s.resolveTenant(ctx)})
	if err != nil {
		return 0, dbgen.Voucher{}, err
	}
	cart := dbgen.Cart{
		ID:                 row.ID,
		UserID:             row.UserID,
		AnonID:             row.AnonID,
		AppliedVoucherCode: row.AppliedVoucherCode,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
		ExpiresAt:          row.ExpiresAt,
	}
	return s.evaluateVoucher(ctx, cart, code)
}

func uuidEqual(a, b pgtype.UUID) bool {
	if !a.Valid || !b.Valid {
		return false
	}
	return a.Bytes == b.Bytes
}
