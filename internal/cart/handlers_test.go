package cart

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// The cart response is assembled from map literals, so these guard the two
// pieces that are easy to get wrong: a missing product image must serialise as
// JSON null rather than an empty string, and a present one must round-trip.
func TestNullableTextSerialisesMissingImageAsNull(t *testing.T) {
	payload := map[string]any{"imageUrl": nullableText(pgtype.Text{})}

	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(encoded) != `{"imageUrl":null}` {
		t.Fatalf("got %s, want {\"imageUrl\":null}", encoded)
	}
}

func TestNullableTextSerialisesPresentImage(t *testing.T) {
	const url = "https://cdn.example/thumb.jpg"
	payload := map[string]any{"imageUrl": nullableText(pgtype.Text{String: url, Valid: true})}

	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded struct {
		ImageURL *string `json:"imageUrl"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.ImageURL == nil || *decoded.ImageURL != url {
		t.Fatalf("imageUrl = %v, want %q", decoded.ImageURL, url)
	}
}

// An empty-but-valid text column must stay an empty string, not collapse to
// null: the two mean different things to the storefront.
func TestNullableTextKeepsEmptyStringDistinctFromNull(t *testing.T) {
	got := nullableText(pgtype.Text{String: "", Valid: true})
	if got == nil {
		t.Fatal("valid empty text became null")
	}
	if *got != "" {
		t.Fatalf("got %q, want empty string", *got)
	}
}

// fakeVoucherDB answers just enough of the apply-voucher query path for a cart
// with one item and no voucher rows: every scan leaves zero values, except the
// voucher lookup which reports no rows.
type fakeVoucherDB struct{}

type fakeRow struct{ err error }

func (r fakeRow) Scan(...any) error { return r.err }

type fakeRows struct{ n int }

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool                                   { r.n++; return r.n == 1 }
func (r *fakeRows) Scan(...any) error                            { return nil }
func (r *fakeRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }

func (fakeVoucherDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (fakeVoucherDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return &fakeRows{}, nil
}
func (fakeVoucherDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, "name: GetVoucherByCode ") {
		return fakeRow{err: pgx.ErrNoRows}
	}
	return fakeRow{}
}

func TestApplyVoucherUnknownCodeIs400VoucherInvalid(t *testing.T) {
	svc := &Service{Q: dbgen.New(fakeVoucherDB{})}
	h := &Handler{Svc: svc}
	r := chi.NewRouter()
	r.Post("/carts/{id}/apply-voucher", h.ApplyVoucher)

	req := httptest.NewRequest(http.MethodPost, "/carts/"+uuid.NewString()+"/apply-voucher", strings.NewReader(`{"code":"NOPE"}`))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != "VOUCHER_INVALID" {
		t.Fatalf("error.code = %q, want VOUCHER_INVALID; body=%s", body.Error.Code, rec.Body.String())
	}
}
