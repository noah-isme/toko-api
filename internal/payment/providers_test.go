package payment

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestMidtransCreateIntentUsesSnapAPI(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/snap/v1/transactions" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("server-key:"))
		if r.Header.Get("Authorization") != wantAuth {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		var body struct {
			Expiry *struct {
				StartTime string `json:"start_time"`
				Unit      string `json:"unit"`
				Duration  *int   `json:"duration"`
			} `json:"expiry"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode snap payload: %v", err)
		}
		if body.Expiry == nil {
			t.Fatal("snap payload has no expiry object")
		}
		if body.Expiry.Unit != "minute" {
			t.Fatalf("expiry.unit = %q, want minute", body.Expiry.Unit)
		}
		// 930 s rounds up to 16 whole minutes (snapExpiryWindow): Midtrans
		// never closes before the local deadline.
		if body.Expiry.Duration == nil || *body.Expiry.Duration != 16 {
			t.Fatalf("expiry.duration = %v, want 16", body.Expiry.Duration)
		}
		if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} [+-]\d{4}$`).MatchString(body.Expiry.StartTime) {
			t.Fatalf("expiry.start_time = %q, want yyyy-MM-dd HH:mm:ss +0700 style", body.Expiry.StartTime)
		}
		start, err := time.Parse("2006-01-02 15:04:05 -0700", body.Expiry.StartTime)
		if err != nil || time.Since(start) > time.Minute || time.Until(start) > time.Minute {
			t.Fatalf("expiry.start_time %q is not the intent creation time (err=%v)", body.Expiry.StartTime, err)
		}
		return jsonResponse(`{"token":"snap-token","redirect_url":"https://pay.example/snap-token"}`), nil
	})}
	result, err := (Midtrans{ServerKey: "server-key", BaseURL: "https://provider.test", HTTPClient: client}).CreateIntent(context.Background(), IntentRequest{OrderID: "order-1", Amount: 12500, ExpiresAtSec: 930})
	if err != nil {
		t.Fatal(err)
	}
	if result.Token != "snap-token" || result.RedirectURL != "https://pay.example/snap-token" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestMidtransRefundUsesIdempotentSnapPayload(t *testing.T) {
	var payloads []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v2/order-1/refund" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, string(body))
		if r.Header.Get("transaction-source") != "SNAP_API" {
			t.Fatalf("transaction-source = %q", r.Header.Get("transaction-source"))
		}
		return jsonResponse(`{"refund_key":"rf-abc-0","status_code":"200","transaction_status":"partial_refund"}`), nil
	})}
	m := Midtrans{ServerKey: "server-key", BaseURL: "https://provider.test", HTTPClient: client}
	res, err := m.Refund(context.Background(), RefundRequest{OrderID: "order-1", RefundKey: "rf-abc-0", Amount: 12500, Reason: "customer return"})
	if err != nil || res.ProviderRef != "rf-abc-0" || res.Status != RefundStatusSucceeded {
		t.Fatalf("refund = %+v err=%v", res, err)
	}
	if !strings.Contains(payloads[0], `"refund_key":"rf-abc-0"`) || !strings.Contains(payloads[0], `"amount":12500`) {
		t.Fatalf("unexpected refund payload: %s", payloads[0])
	}
	if _, err := m.Refund(context.Background(), RefundRequest{OrderID: "order-1", RefundKey: "rf-abc-1", Amount: 12500, Reason: "customer return"}); err != nil {
		t.Fatal(err)
	}
	if payloads[0] == payloads[1] || !strings.Contains(payloads[1], `"refund_key":"rf-abc-1"`) {
		t.Fatalf("different keys must produce different payloads: %v", payloads)
	}
}

func TestXenditCreateIntentUsesInvoiceAPI(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v2/invoices" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
			t.Fatal("missing basic auth")
		}
		return jsonResponse(`{"id":"invoice-1","invoice_url":"https://invoice.example/1"}`), nil
	})}
	result, err := (Xendit{SecretKey: "xnd-key", BaseURL: "https://provider.test", HTTPClient: client}).CreateIntent(context.Background(), IntentRequest{OrderID: "order-2", Amount: 9900, ExpiresAtSec: 900})
	if err != nil {
		t.Fatal(err)
	}
	if result.Token != "invoice-1" || result.RedirectURL != "https://invoice.example/1" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestXenditWebhookUsesCallbackToken(t *testing.T) {
	body := []byte(`{"external_id":"order-3","amount":1000,"status":"PAID"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(string(body)))
	req.Header.Set("x-callback-token", "callback-token")
	result, err := (Xendit{CallbackToken: "callback-token"}).VerifyWebhook(req, body)
	if err != nil || !result.Valid || result.OrderID != "order-3" || result.Status != "PAID" {
		t.Fatalf("unexpected webhook result: %+v err=%v", result, err)
	}
}

func TestMidtransVerifyWebhookSignature(t *testing.T) {
	const serverKey = "SB-Mid-server-test-key"
	const orderID, statusCode, gross = "order-1", "200", "150000.00"

	plain := func(key string) string {
		sum := sha512.Sum512([]byte(orderID + statusCode + gross + key))
		return hex.EncodeToString(sum[:])
	}
	oldHMAC := func(key string) string {
		mac := hmac.New(sha512.New, []byte(key))
		mac.Write([]byte(orderID + statusCode + gross + key))
		return hex.EncodeToString(mac.Sum(nil))
	}
	body := func(gross, sig, status string) []byte {
		payload := map[string]string{
			"order_id": orderID, "status_code": statusCode, "gross_amount": gross,
			"transaction_status": status,
		}
		if sig != "" {
			payload["signature_key"] = sig
		}
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	tests := []struct {
		name       string
		serverKey  string
		body       []byte
		wantValid  bool
		wantErr    string
		wantStatus string
	}{
		{"plain sha512 valid", serverKey, body(gross, plain(serverKey), "settlement"), true, "", "PAID"},
		{"old hmac scheme rejected", serverKey, body(gross, oldHMAC(serverKey), "settlement"), false, "invalid signature", ""},
		{"tampered gross_amount rejected", serverKey, body("1.00", plain(serverKey), "settlement"), false, "invalid signature", ""},
		{"empty server key rejects", "", body(gross, plain(""), "settlement"), false, "invalid signature", ""},
		// Pinned: Midtrans emits lowercase hex, so uppercase is rejected (strict compare).
		{"uppercase hex rejected", serverKey, body(gross, strings.ToUpper(plain(serverKey)), "settlement"), false, "invalid signature", ""},
		{"missing signature_key rejected", serverKey, body(gross, "", "settlement"), false, "invalid signature", ""},
		{"status settlement", serverKey, body(gross, plain(serverKey), "settlement"), true, "", "PAID"},
		{"status deny", serverKey, body(gross, plain(serverKey), "deny"), true, "", "FAILED"},
		{"status expire", serverKey, body(gross, plain(serverKey), "expire"), true, "", "EXPIRED"},
		{"status cancel", serverKey, body(gross, plain(serverKey), "cancel"), true, "", "FAILED"},
		{"status pending", serverKey, body(gross, plain(serverKey), "pending"), true, "", "PENDING"},
		// TODO: capture + fraud_status handling is pre-existing and out of scope
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := (Midtrans{ServerKey: tc.serverKey}).VerifyWebhook(nil, tc.body)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Valid != tc.wantValid {
				t.Fatalf("Valid = %v, want %v (err=%v)", result.Valid, tc.wantValid, result.Err)
			}
			if !tc.wantValid {
				if result.Err == nil || result.Err.Error() != tc.wantErr {
					t.Fatalf("Err = %v, want %q", result.Err, tc.wantErr)
				}
				return
			}
			if result.Amount != 150000 || result.OrderID != orderID {
				t.Fatalf("unexpected result: %+v", result)
			}
			if result.Status != tc.wantStatus {
				t.Fatalf("Status = %v, want %v", result.Status, tc.wantStatus)
			}
		})
	}
}

func TestMidtransCreateIntentSendsSnapExpiry(t *testing.T) {
	var sent map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		return jsonResponse(`{"token":"snap-token","redirect_url":"https://pay.example/snap-token"}`), nil
	})}
	before := time.Now().Truncate(time.Second)
	result, err := (Midtrans{ServerKey: "server-key", BaseURL: "https://provider.test", HTTPClient: client}).CreateIntent(context.Background(), IntentRequest{OrderID: "order-1", Amount: 12500, ExpiresAtSec: 900})
	if err != nil {
		t.Fatal(err)
	}
	expiry, ok := sent["expiry"].(map[string]any)
	if !ok {
		t.Fatalf("snap request has no expiry: %v", sent)
	}
	if expiry["unit"] != "minute" || expiry["duration"] != float64(15) {
		t.Fatalf("unexpected expiry: %v", expiry)
	}
	start, err := time.Parse("2006-01-02 15:04:05 -0700", expiry["start_time"].(string))
	if err != nil {
		t.Fatalf("start_time format: %v", err)
	}
	if !strings.HasSuffix(expiry["start_time"].(string), "+0700") {
		t.Fatalf("start_time must be in WIB: %v", expiry["start_time"])
	}
	if start.Before(before) || start.After(time.Now()) {
		t.Fatalf("start_time %v not within the call window", start)
	}
	// The local deadline is exactly the provider's deadline.
	if got, want := result.ExpiresAt, start.Add(15*time.Minute).Unix(); got != want {
		t.Fatalf("ExpiresAt = %d, want %d", got, want)
	}
	if !result.ExpirySynced {
		t.Fatal("ExpirySynced must be set when the Snap expiry was sent")
	}
	// The marker is what the checkout-expiry job reads from provider_payload.
	stored, _ := json.Marshal(map[string]any{"response": result})
	var decoded struct {
		Response map[string]any `json:"response"`
	}
	if err := json.Unmarshal(stored, &decoded); err != nil || decoded.Response["ExpirySynced"] != true {
		t.Fatalf("stored payload lacks response.ExpirySynced: %s", stored)
	}
}

func TestSnapExpiryWindowRoundsUpToMinutes(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
	start, minutes := snapExpiryWindow(now, 61)
	if minutes != 2 || !start.Equal(now.Truncate(time.Second)) {
		t.Fatalf("got start=%v minutes=%d", start, minutes)
	}
	if _, minutes := snapExpiryWindow(now, 0); minutes != 0 {
		t.Fatalf("zero TTL must not send an expiry, got %d", minutes)
	}
}
