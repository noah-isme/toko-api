//go:build integration

package user

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/noah-isme/backend-toko/internal/common"
	fx "github.com/noah-isme/backend-toko/internal/testutil/pgfixture"
)

// End-to-end PATCH semantics against Postgres.
// Run with: TEST_DATABASE_URL=<migrated db> go test -tags integration ./internal/user
func TestAddressPatchIntegration(t *testing.T) {
	d := fx.Open(t)
	userID, _ := d.User()
	uid := fx.UUIDString(userID)
	h := &Handler{Service: NewService(d.Pool)}

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(common.WithUserID(r.Context(), uid)))
		})
	})
	router.Post("/addresses", h.Create)
	router.Patch("/addresses/{addressID}", h.Update)

	do := func(method, path, body string) (int, Address) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out struct {
			Data Address `json:"data"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Data
	}

	createBody := `{"label":"Home","receiverName":"Budi","phone":"0811","country":"ID","province":"DKI","city":"Jakarta","postalCode":"10110","addressLine1":"Jl. A 1","addressLine2":"Blok B"}`
	code, first := do(http.MethodPost, "/addresses", createBody)
	if code != http.StatusCreated {
		t.Fatalf("create = %d", code)
	}
	_, second := do(http.MethodPost, "/addresses", strings.Replace(createBody, `"label":"Home"`, `"label":"Work","isDefault":true`, 1))
	if !second.IsDefault {
		t.Fatal("second address should be the default")
	}

	// Set default on the first address: only isDefault changes, the other
	// default is cleared.
	code, got := do(http.MethodPatch, "/addresses/"+first.ID, `{"isDefault":true}`)
	if code != http.StatusOK || !got.IsDefault || got.ReceiverName != "Budi" || got.Phone != "0811" || got.City != "Jakarta" ||
		got.AddressLine1 != "Jl. A 1" || got.AddressLine2 != "Blok B" || got.PostalCode != "10110" || got.Label != "Home" {
		t.Fatalf("set default wiped fields: %d %+v", code, got)
	}
	if n := d.Int(`SELECT COUNT(*) FROM addresses WHERE user_id = $1 AND is_default`, userID); n != 1 {
		t.Fatalf("default addresses = %d, want 1", n)
	}

	// Editing one field without isDefault keeps the default flag.
	code, got = do(http.MethodPatch, "/addresses/"+first.ID, `{"city":"Bandung"}`)
	if code != http.StatusOK || got.City != "Bandung" || !got.IsDefault || got.ReceiverName != "Budi" {
		t.Fatalf("edit city: %d %+v", code, got)
	}

	// Clearing an optional field works.
	code, got = do(http.MethodPatch, "/addresses/"+first.ID, `{"addressLine2":""}`)
	if code != http.StatusOK || got.AddressLine2 != "" || got.City != "Bandung" {
		t.Fatalf("clear addressLine2: %d %+v", code, got)
	}

	// An explicit empty required field is a 400 and writes nothing.
	code, _ = do(http.MethodPatch, "/addresses/"+first.ID, `{"phone":""}`)
	if code != http.StatusBadRequest {
		t.Fatalf("empty phone = %d, want 400", code)
	}
	if phone := d.Str(`SELECT phone FROM addresses WHERE id = $1`, first.ID); phone != "0811" {
		t.Fatalf("phone after rejected patch = %q", phone)
	}

	// Unknown address stays 404.
	if code, _ = do(http.MethodPatch, "/addresses/"+fx.UUIDString(userID), `{"city":"X"}`); code != http.StatusNotFound {
		t.Fatalf("unknown address = %d, want 404", code)
	}
}
