package shipping_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/shipping"
)

type fakeReplayStore struct {
	results []bool
	err     error
	calls   int
}

func (f *fakeReplayStore) SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.BoolCmd {
	f.calls++
	if len(f.results) == 0 {
		return redis.NewBoolResult(true, f.err)
	}
	res := f.results[0]
	f.results = f.results[1:]
	return redis.NewBoolResult(res, f.err)
}

func TestWebhookReplayProtection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	orderID := uuid.New()
	userID := uuid.New()

	queries := newMockQueries()
	queries.addOrder(dbgen.Order{ID: toPGUUID(orderID), UserID: toPGUUID(userID), Status: dbgen.OrderStatusPAID}, "buyer@example.com")

	svc := &shipping.Service{
		Q:                      queries,
		Mail:                   &recordingMailer{},
		NotifyOnShipped:        true,
		NotifyOnOutForDelivery: true,
		NotifyOnDelivered:      true,
	}

	_, err := svc.Create(ctx, testTenantID, toPGUUID(orderID), "jne", "TRACK123")
	require.NoError(t, err)

	replay := &fakeReplayStore{results: []bool{true, false}}
	wh := shipping.Webhook{Svc: svc, Replay: replay, ReplayTTL: time.Minute, Secret: testWebhookSecret, AppEnv: "production"}

	rr := callShippingWebhook(t, wh, orderID, testWebhookSecret)
	require.Equal(t, http.StatusNoContent, rr.Code)
	require.Len(t, queries.events, 1)

	rr2 := callShippingWebhook(t, wh, orderID, testWebhookSecret)
	require.Equal(t, http.StatusConflict, rr2.Code)
	require.Len(t, queries.events, 1)
}

const testWebhookSecret = "courier-shared-secret"

// callShippingWebhook posts a "shipped" update for orderID; secret == "" sends
// no X-Webhook-Secret header.
func callShippingWebhook(t *testing.T, wh shipping.Webhook, orderID uuid.UUID, secret string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"orderId": orderID.String(), "externalStatus": "shipped"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/shipping/mock", bytes.NewReader(body))
	if secret != "" {
		req.Header.Set("X-Webhook-Secret", secret)
	}
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("courier", "mock")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rr := httptest.NewRecorder()
	wh.Handle(rr, req)
	return rr
}

// newWebhookFixture returns a service whose PAID order already has a PENDING
// shipment, so an accepted "shipped" callback records exactly one event.
func newWebhookFixture(t *testing.T) (*shipping.Service, *mockQueries, uuid.UUID) {
	t.Helper()
	orderID := uuid.New()
	queries := newMockQueries()
	queries.addOrder(dbgen.Order{ID: toPGUUID(orderID), UserID: toPGUUID(uuid.New()), Status: dbgen.OrderStatusPAID}, "buyer@example.com")
	svc := &shipping.Service{Q: queries}
	_, err := svc.Create(context.Background(), testTenantID, toPGUUID(orderID), "jne", "TRACK123")
	require.NoError(t, err)
	return svc, queries, orderID
}

func TestWebhookSecretAuthentication(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		secret     string // configured SHIPPING_WEBHOOK_SECRET
		appEnv     string
		header     string // X-Webhook-Secret sent
		wantCode   int
		wantEvents int
		wantWarn   bool
	}{
		{name: "correct secret is processed", secret: testWebhookSecret, appEnv: "production", header: testWebhookSecret, wantCode: http.StatusNoContent, wantEvents: 1},
		{name: "wrong secret is rejected", secret: testWebhookSecret, appEnv: "production", header: "not-the-secret", wantCode: http.StatusUnauthorized},
		{name: "missing secret header is rejected", secret: testWebhookSecret, appEnv: "development", header: "", wantCode: http.StatusUnauthorized},
		{name: "unset secret in development is processed with a warning", secret: "", appEnv: "development", header: "", wantCode: http.StatusNoContent, wantEvents: 1, wantWarn: true},
		{name: "unset secret in production is rejected", secret: "", appEnv: "production", header: "", wantCode: http.StatusUnauthorized},
		{name: "unset secret in staging is rejected", secret: "", appEnv: "staging", header: "anything", wantCode: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, queries, orderID := newWebhookFixture(t)
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			replay := &fakeReplayStore{}
			wh := shipping.Webhook{Svc: svc, Replay: replay, ReplayTTL: time.Minute, Secret: tc.secret, AppEnv: tc.appEnv, Logger: &logger}

			rr := callShippingWebhook(t, wh, orderID, tc.header)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())
			require.Len(t, queries.events, tc.wantEvents)
			if tc.wantCode == http.StatusUnauthorized {
				require.Contains(t, rr.Body.String(), `"UNAUTHORIZED"`)
				require.Zero(t, replay.calls, "a rejected request must not touch replay protection")
			}
			if tc.wantWarn {
				require.Contains(t, logs.String(), `"level":"warn"`)
				require.Contains(t, logs.String(), "SHIPPING_WEBHOOK_SECRET")
			} else {
				require.NotContains(t, logs.String(), `"level":"warn"`)
			}
		})
	}
}
