package user

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/noah-isme/backend-toko/internal/common"
	db "github.com/noah-isme/backend-toko/internal/db/gen"
)

const (
	httpStatusBadRequest   = 400
	httpStatusUnauthorized = 401
	httpStatusNotFound     = 404
)

// Address represents a user address in API-friendly format.
type Address struct {
	ID           string    `json:"id"`
	Label        string    `json:"label,omitempty"`
	ReceiverName string    `json:"receiverName,omitempty"`
	Phone        string    `json:"phone,omitempty"`
	Country      string    `json:"country,omitempty"`
	Province     string    `json:"province,omitempty"`
	City         string    `json:"city,omitempty"`
	PostalCode   string    `json:"postalCode,omitempty"`
	AddressLine1 string    `json:"addressLine1,omitempty"`
	AddressLine2 string    `json:"addressLine2,omitempty"`
	IsDefault    bool      `json:"isDefault"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// AddressInput captures payload for creating or updating an address.
type AddressInput struct {
	Label        string
	ReceiverName string
	Phone        string
	Country      string
	Province     string
	City         string
	PostalCode   string
	AddressLine1 string
	AddressLine2 string
	IsDefault    bool
}

// Optional is a JSON value that records whether it was present in the payload.
// Set is false when the key was absent, which for PATCH means "keep the stored
// value". Null is true when the key was present with an explicit JSON null.
type Optional[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// UnmarshalJSON marks the value as present. encoding/json never calls it for an
// absent key, so Set stays false in that case.
func (o *Optional[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.Null = true
		var zero T
		o.Value = zero
		return nil
	}
	o.Null = false
	return json.Unmarshal(data, &o.Value)
}

// AddressPatch is the PATCH payload: every field is optional and only the
// fields present in the request body are changed.
type AddressPatch struct {
	Label        Optional[string] `json:"label"`
	ReceiverName Optional[string] `json:"receiverName"`
	Phone        Optional[string] `json:"phone"`
	Country      Optional[string] `json:"country"`
	Province     Optional[string] `json:"province"`
	City         Optional[string] `json:"city"`
	PostalCode   Optional[string] `json:"postalCode"`
	AddressLine1 Optional[string] `json:"addressLine1"`
	AddressLine2 Optional[string] `json:"addressLine2"`
	IsDefault    Optional[bool]   `json:"isDefault"`
}

// Service orchestrates address book operations.
type Service struct {
	pool    *pgxpool.Pool
	queries *db.Queries
}

// NewService constructs a new address service.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, queries: db.New(pool)}
}

// List returns paginated addresses for a user.
func (s *Service) List(ctx context.Context, userID string, page, perPage int) ([]Address, int64, error) {
	uid, err := toUUID(userID)
	if err != nil {
		return nil, 0, common.NewAppError("UNAUTHORIZED", "unauthorized", httpStatusUnauthorized, nil)
	}
	if perPage <= 0 {
		perPage = 20
	}
	if page <= 0 {
		page = 1
	}
	offset := int32((page - 1) * perPage)
	limit := int32(perPage)

	rows, err := s.queries.ListAddressesByUser(ctx, db.ListAddressesByUserParams{UserID: uid, Limit: limit, Offset: offset})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.queries.CountAddressesByUser(ctx, uid)
	if err != nil {
		return nil, 0, err
	}
	addresses := make([]Address, 0, len(rows))
	for _, row := range rows {
		addresses = append(addresses, convertAddress(row))
	}
	return addresses, total, nil
}

// Create inserts a new address for the given user.
func (s *Service) Create(ctx context.Context, userID string, input AddressInput) (Address, error) {
	uid, err := toUUID(userID)
	if err != nil {
		return Address{}, common.NewAppError("UNAUTHORIZED", "unauthorized", httpStatusUnauthorized, nil)
	}
	if strings.TrimSpace(input.AddressLine1) == "" {
		return Address{}, common.NewAppError("VALIDATION_ERROR", "addressLine1 is required", httpStatusBadRequest, nil)
	}
	if strings.TrimSpace(input.ReceiverName) == "" {
		return Address{}, common.NewAppError("VALIDATION_ERROR", "receiverName is required", httpStatusBadRequest, nil)
	}
	if strings.TrimSpace(input.Phone) == "" {
		return Address{}, common.NewAppError("VALIDATION_ERROR", "phone is required", httpStatusBadRequest, nil)
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Address{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	qtx := s.queries.WithTx(tx)
	if input.IsDefault {
		if err := qtx.UnsetDefaultAddresses(ctx, db.UnsetDefaultAddressesParams{UserID: uid}); err != nil {
			return Address{}, err
		}
	}

	created, err := qtx.CreateAddress(ctx, db.CreateAddressParams{
		UserID:       uid,
		Label:        toText(input.Label),
		ReceiverName: toText(input.ReceiverName),
		Phone:        toText(input.Phone),
		Country:      toText(input.Country),
		Province:     toText(input.Province),
		City:         toText(input.City),
		PostalCode:   toText(input.PostalCode),
		AddressLine1: toText(input.AddressLine1),
		AddressLine2: toText(input.AddressLine2),
		IsDefault:    input.IsDefault,
	})
	if err != nil {
		return Address{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Address{}, err
	}
	return convertAddress(created), nil
}

// Update applies a partial update to an existing address. Fields absent from
// the patch keep their stored values; see applyPatch for the rules.
func (s *Service) Update(ctx context.Context, userID, addressID string, patch AddressPatch) (Address, error) {
	uid, err := toUUID(userID)
	if err != nil {
		return Address{}, common.NewAppError("UNAUTHORIZED", "unauthorized", httpStatusUnauthorized, nil)
	}
	aid, err := toUUID(addressID)
	if err != nil {
		return Address{}, common.NewAppError("NOT_FOUND", "address not found", httpStatusNotFound, nil)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Address{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	qtx := s.queries.WithTx(tx)
	existing, err := qtx.GetAddressByID(ctx, db.GetAddressByIDParams{ID: aid, UserID: uid})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Address{}, common.NewAppError("NOT_FOUND", "address not found", httpStatusNotFound, nil)
		}
		return Address{}, err
	}

	params, err := applyPatch(existing, patch)
	if err != nil {
		return Address{}, err
	}

	if params.IsDefault {
		if err := qtx.UnsetDefaultAddresses(ctx, db.UnsetDefaultAddressesParams{UserID: uid, ExcludeID: aid}); err != nil {
			return Address{}, err
		}
	}

	updated, err := qtx.UpdateAddress(ctx, params)
	if err != nil {
		return Address{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Address{}, err
	}
	return convertAddress(updated), nil
}

// applyPatch merges patch onto the stored row and returns the full set of
// column values to write.
//
//   - A field absent from the patch keeps its stored value (including isDefault).
//   - receiverName, phone, city, addressLine1 and postalCode are required: an
//     explicit empty, whitespace-only or null value is rejected with 400.
//   - label, country, province and addressLine2 are optional: an explicit empty
//     string or null clears them.
//   - isDefault must be a boolean when present; null is rejected with 400.
func applyPatch(existing db.Address, patch AddressPatch) (db.UpdateAddressParams, error) {
	params := db.UpdateAddressParams{
		ID:           existing.ID,
		UserID:       existing.UserID,
		Label:        existing.Label,
		ReceiverName: existing.ReceiverName,
		Phone:        existing.Phone,
		Country:      existing.Country,
		Province:     existing.Province,
		City:         existing.City,
		PostalCode:   existing.PostalCode,
		AddressLine1: existing.AddressLine1,
		AddressLine2: existing.AddressLine2,
		IsDefault:    existing.IsDefault,
	}
	fields := []struct {
		name     string
		in       Optional[string]
		dst      *pgtype.Text
		required bool
	}{
		{"receiverName", patch.ReceiverName, &params.ReceiverName, true},
		{"phone", patch.Phone, &params.Phone, true},
		{"city", patch.City, &params.City, true},
		{"postalCode", patch.PostalCode, &params.PostalCode, true},
		{"addressLine1", patch.AddressLine1, &params.AddressLine1, true},
		{"label", patch.Label, &params.Label, false},
		{"country", patch.Country, &params.Country, false},
		{"province", patch.Province, &params.Province, false},
		{"addressLine2", patch.AddressLine2, &params.AddressLine2, false},
	}
	for _, f := range fields {
		if !f.in.Set {
			continue
		}
		text := toText(f.in.Value) // zero value for null, NULL for empty
		if f.required && (f.in.Null || !text.Valid) {
			return db.UpdateAddressParams{}, common.NewAppError("VALIDATION_ERROR", f.name+" is required", httpStatusBadRequest, nil)
		}
		*f.dst = text
	}
	if patch.IsDefault.Set {
		if patch.IsDefault.Null {
			return db.UpdateAddressParams{}, common.NewAppError("VALIDATION_ERROR", "isDefault must be a boolean", httpStatusBadRequest, nil)
		}
		params.IsDefault = patch.IsDefault.Value
	}
	return params, nil
}

// Delete removes an address.
func (s *Service) Delete(ctx context.Context, userID, addressID string) error {
	uid, err := toUUID(userID)
	if err != nil {
		return common.NewAppError("UNAUTHORIZED", "unauthorized", httpStatusUnauthorized, nil)
	}
	aid, err := toUUID(addressID)
	if err != nil {
		return common.NewAppError("NOT_FOUND", "address not found", httpStatusNotFound, nil)
	}
	if _, err := s.queries.GetAddressByID(ctx, db.GetAddressByIDParams{ID: aid, UserID: uid}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return common.NewAppError("NOT_FOUND", "address not found", httpStatusNotFound, nil)
		}
		return err
	}
	if err := s.queries.DeleteAddress(ctx, db.DeleteAddressParams{ID: aid, UserID: uid}); err != nil {
		return err
	}
	return nil
}

func convertAddress(row db.Address) Address {
	return Address{
		ID:           uuidString(row.ID),
		Label:        textToString(row.Label),
		ReceiverName: textToString(row.ReceiverName),
		Phone:        textToString(row.Phone),
		Country:      textToString(row.Country),
		Province:     textToString(row.Province),
		City:         textToString(row.City),
		PostalCode:   textToString(row.PostalCode),
		AddressLine1: textToString(row.AddressLine1),
		AddressLine2: textToString(row.AddressLine2),
		IsDefault:    row.IsDefault,
		CreatedAt:    timeFromPG(row.CreatedAt),
		UpdatedAt:    timeFromPG(row.UpdatedAt),
	}
}

func toUUID(value string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(value); err != nil {
		return pgtype.UUID{}, err
	}
	return id, nil
}

func uuidString(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	u, err := uuid.FromBytes(id.Bytes[:])
	if err != nil {
		return ""
	}
	return u.String()
}

func toText(value string) pgtype.Text {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: trimmed, Valid: true}
}

func textToString(value pgtype.Text) string {
	if !value.Valid {
		return ""
	}
	return value.String
}

func timeFromPG(ts pgtype.Timestamptz) time.Time {
	if !ts.Valid {
		return time.Time{}
	}
	return ts.Time
}
