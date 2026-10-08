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
		// 930 s rounds down to 15 whole minutes.
		if body.Expiry.Duration == nil || *body.Expiry.Duration != 15 {
			t.Fatalf("expiry.duration = %v, want 15", body.Expiry.Duration)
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

func TestMidtransExpiryMinimumOneMinute(t *testing.T) {
	for _, sec := range []int{0, 30, 59} {
		got := midtransExpiry(time.Now(), sec)
		if got["duration"] != 1 || got["unit"] != "minute" {
			t.Fatalf("ExpiresAtSec=%d: expiry = %v, want duration 1 minute", sec, got)
		}
	}
}

func TestMidtransRefundUsesIdempotentSnapPayload(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v2/order-1/refund" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		payload := string(body)
		if !strings.Contains(payload, `"refund_key":"order-1-refund"`) || !strings.Contains(payload, `"amount":12500`) {
			t.Fatalf("unexpected refund payload: %s", payload)
		}
		if r.Header.Get("transaction-source") != "SNAP_API" {
			t.Fatalf("transaction-source = %q", r.Header.Get("transaction-source"))
		}
		return jsonResponse(`{"refund_key":"order-1-refund","status_code":"200"}`), nil
	})}
	ref, err := (Midtrans{ServerKey: "server-key", BaseURL: "https://provider.test", HTTPClient: client}).Refund(context.Background(), "order-1", 12500, "customer return")
	if err != nil || ref != "order-1-refund" {
		t.Fatalf("refund = %q err=%v", ref, err)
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
