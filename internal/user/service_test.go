package user

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/noah-isme/backend-toko/internal/common"
	db "github.com/noah-isme/backend-toko/internal/db/gen"
)

func txt(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func storedAddress(isDefault bool) db.Address {
	return db.Address{
		ID:           pgtype.UUID{Bytes: [16]byte{1}, Valid: true},
		UserID:       pgtype.UUID{Bytes: [16]byte{2}, Valid: true},
		Label:        txt("Home"),
		ReceiverName: txt("Budi Santoso"),
		Phone:        txt("+628123"),
		Country:      txt("Indonesia"),
		Province:     txt("DKI Jakarta"),
		City:         txt("Jakarta Pusat"),
		PostalCode:   txt("10110"),
		AddressLine1: txt("Jl. Thamrin 1"),
		AddressLine2: txt("Tower A"),
		IsDefault:    isDefault,
	}
}

// patchFromJSON decodes a request body the same way the handler does.
func patchFromJSON(t *testing.T, body string) AddressPatch {
	t.Helper()
	var p AddressPatch
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return p
}

func TestApplyPatch(t *testing.T) {
	tests := []struct {
		name      string
		isDefault bool // stored default flag
		body      string
		mutate    func(*db.UpdateAddressParams) // expected differences from the stored row
		wantErr   string                        // validation message; empty means success
	}{
		{
			name: "set default only keeps every other field",
			body: `{"isDefault":true}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.IsDefault = true
			},
		},
		{
			name: "empty body changes nothing",
			body: `{}`,
			mutate: func(p *db.UpdateAddressParams) {
			},
		},
		{
			name: "single field edit keeps the rest",
			body: `{"city":"Bandung"}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.City = txt("Bandung")
			},
		},
		{
			name:      "is_default absent keeps a true default",
			isDefault: true,
			body:      `{"phone":"+628999"}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.Phone = txt("+628999")
			},
		},
		{
			name:      "explicit isDefault false un-defaults",
			isDefault: true,
			body:      `{"isDefault":false}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.IsDefault = false
			},
		},
		{
			name: "values are trimmed like create",
			body: `{"receiverName":"  Siti  "}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.ReceiverName = txt("Siti")
			},
		},
		{
			name: "empty addressLine2 clears it",
			body: `{"addressLine2":""}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.AddressLine2 = pgtype.Text{}
			},
		},
		{
			name: "null addressLine2 clears it",
			body: `{"addressLine2":null}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.AddressLine2 = pgtype.Text{}
			},
		},
		{
			name: "optional label, province and country can be cleared",
			body: `{"label":"","province":null,"country":""}`,
			mutate: func(p *db.UpdateAddressParams) {
				p.Label = pgtype.Text{}
				p.Province = pgtype.Text{}
				p.Country = pgtype.Text{}
			},
		},
		{name: "empty receiverName is rejected", body: `{"receiverName":""}`, wantErr: "receiverName is required"},
		{name: "blank phone is rejected", body: `{"phone":"   "}`, wantErr: "phone is required"},
		{name: "empty city is rejected", body: `{"city":""}`, wantErr: "city is required"},
		{name: "empty addressLine1 is rejected", body: `{"addressLine1":""}`, wantErr: "addressLine1 is required"},
		{name: "empty postalCode is rejected", body: `{"postalCode":""}`, wantErr: "postalCode is required"},
		{name: "null required field is rejected", body: `{"city":null}`, wantErr: "city is required"},
		{name: "null isDefault is rejected", body: `{"isDefault":null}`, wantErr: "isDefault must be a boolean"},
		{
			name:    "an invalid field rejects the whole patch",
			body:    `{"label":"Work","city":""}`,
			wantErr: "city is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := storedAddress(tt.isDefault)
			got, err := applyPatch(existing, patchFromJSON(t, tt.body))
			if tt.wantErr != "" {
				var appErr *common.AppError
				if !errors.As(err, &appErr) {
					t.Fatalf("err = %v, want AppError", err)
				}
				if appErr.HTTPStatus != httpStatusBadRequest || appErr.Code != "VALIDATION_ERROR" || appErr.Message != tt.wantErr {
					t.Fatalf("err = %d %s %q, want 400 VALIDATION_ERROR %q", appErr.HTTPStatus, appErr.Code, appErr.Message, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := db.UpdateAddressParams{
				ID: existing.ID, UserID: existing.UserID,
				Label: existing.Label, ReceiverName: existing.ReceiverName, Phone: existing.Phone,
				Country: existing.Country, Province: existing.Province, City: existing.City,
				PostalCode: existing.PostalCode, AddressLine1: existing.AddressLine1,
				AddressLine2: existing.AddressLine2, IsDefault: existing.IsDefault,
			}
			tt.mutate(&want)
			if got != want {
				t.Fatalf("params mismatch\n got: %+v\nwant: %+v", got, want)
			}
		})
	}
}

func TestOptionalDecoding(t *testing.T) {
	p := patchFromJSON(t, `{"city":"","label":null,"phone":"1","isDefault":false}`)
	if !p.City.Set || p.City.Null || p.City.Value != "" {
		t.Errorf("empty string: %+v", p.City)
	}
	if !p.Label.Set || !p.Label.Null {
		t.Errorf("null: %+v", p.Label)
	}
	if !p.Phone.Set || p.Phone.Value != "1" {
		t.Errorf("value: %+v", p.Phone)
	}
	if !p.IsDefault.Set || p.IsDefault.Value {
		t.Errorf("false bool must be present: %+v", p.IsDefault)
	}
	if p.AddressLine2.Set || p.ReceiverName.Set {
		t.Errorf("absent keys must not be Set: %+v %+v", p.AddressLine2, p.ReceiverName)
	}
	var bad AddressPatch
	if err := json.Unmarshal([]byte(`{"city":5}`), &bad); err == nil {
		t.Error("a non-string city must fail to decode")
	}
}

// Create keeps the full-payload semantics: the same JSON body that PATCH treats
// as partial still validates and writes every field.
func TestCreateRequestDecodingUnchanged(t *testing.T) {
	var req addressRequest
	if err := json.Unmarshal([]byte(`{"receiverName":"A","phone":"1","addressLine1":"x","isDefault":true}`), &req); err != nil {
		t.Fatal(err)
	}
	in := toInput(req)
	if in.ReceiverName != "A" || in.Phone != "1" || in.AddressLine1 != "x" || !in.IsDefault || in.City != "" {
		t.Fatalf("unexpected create input: %+v", in)
	}
}
