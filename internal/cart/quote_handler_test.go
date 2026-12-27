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

	"github.com/noah-isme/backend-toko/internal/shipping"
)

// weightEchoClient prices by weight so a weight that leaks through from the
// request body would change the quoted rates.
type weightEchoClient struct {
	weights []int
}

func (c *weightEchoClient) Rates(_ context.Context, r shipping.RateReq) ([]shipping.Rate, error) {
	c.weights = append(c.weights, r.WeightGram)
	return []shipping.Rate{{Service: "REG", Price: int64(r.WeightGram) * 15, ETD: "2-3", Courier: r.Courier}}, nil
}

func quoteRequest(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/carts/x/quote/shipping", strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", uuid.NewString())
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()
	h.QuoteShipping(rec, req)
	return rec
}

func TestQuoteShippingIgnoresBodyWeight(t *testing.T) {
	client := &weightEchoClient{}
	h := &Handler{Quoter: &shipping.Quoter{Client: client, DefaultWeightGram: 1000, Couriers: []string{"jne"}}}

	light := quoteRequest(t, h, `{"destination":"Jakarta","courier":"jne","weightGram":200}`)
	heavy := quoteRequest(t, h, `{"destination":"Jakarta","courier":"jne","weightGram":50000}`)
	if light.Code != http.StatusOK || heavy.Code != http.StatusOK {
		t.Fatalf("status = %d / %d, want 200 (%s / %s)", light.Code, heavy.Code, light.Body, heavy.Body)
	}
	if light.Body.String() != heavy.Body.String() {
		t.Fatalf("rates differ by weightGram:\n%s\n%s", light.Body, heavy.Body)
	}
	for _, w := range client.weights {
		if w != 1000 {
			t.Fatalf("provider weights = %v, want only the server default 1000", client.weights)
		}
	}
	var resp struct {
		Data []shipping.Rate `json:"data"`
	}
	if err := json.Unmarshal(light.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].Service != "REG" || resp.Data[0].Price != 15000 || resp.Data[0].Courier != "jne" {
		t.Fatalf("data = %+v", resp.Data)
	}
}

func TestQuoteShippingRejectsCourierOutsideAllowList(t *testing.T) {
	client := &weightEchoClient{}
	h := &Handler{Quoter: &shipping.Quoter{Client: client, Couriers: []string{"jne"}}}
	for _, body := range []string{
		`{"destination":"Jakarta","courier":"tiki"}`,
		`{"destination":"Jakarta"}`,
	} {
		rec := quoteRequest(t, h, body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"BAD_REQUEST"`) {
			t.Fatalf("body %s: status = %d (%s), want 400 BAD_REQUEST", body, rec.Code, rec.Body)
		}
	}
	if len(client.weights) != 0 {
		t.Fatalf("provider was called %d times for a refused courier", len(client.weights))
	}
}

func TestQuoteShippingWithoutQuoterIs503(t *testing.T) {
	rec := quoteRequest(t, &Handler{}, `{"destination":"Jakarta","courier":"jne"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}
