package wave

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/noobmaisfier/pay"
)

// Vecteur de test publié dans https://docs.wave.com/webhook ("Example Wave-Signature validation").
const (
	docSecret    = "wave_sn_WHS_xz4m6g8rjs9bshxy05xj4khcvjv7j3hcp4fbpvv6met0zdrjvezg"
	docSignature = "t=1667920421,v1=53c971695230e9c51b1030d673eee76e70bbcdf8a7c5b8c1d44e0b8b1329647b"
	docBody      = `{"id": "AE_ijzo7oGgrlM7", "type": "checkout.session.completed", "data": {"id": "cos-1b01sghpg100j", "amount": "100", "checkout_status": "complete", "client_reference": null, "currency": "XOF", "error_url": "https://example.com/error", "last_payment_error": null, "business_name": "Annas Apiaries", "payment_status": "succeeded", "success_url": "https://example.com/success", "wave_launch_url": "https://pay.wave.com/c/cos-1b01sghpg100j?a=100&c=XOF&m=Annas%20Apiaries", "when_completed": "2022-11-08T15:05:45Z", "when_created": "2022-11-08T15:05:32Z", "when_expires": "2022-11-09T15:05:32Z", "transaction_id": "TCN4Y4ZC3FM"}}`
)

func newClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	if cfg.APIKey == "" {
		cfg.APIKey = "wave_sn_test_key"
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func at(sec int64) func() time.Time { return func() time.Time { return time.Unix(sec, 0) } }

func signedHeader(secret string, ts int64, body string) http.Header {
	h := http.Header{}
	h.Set("Wave-Signature", "t="+itoa(ts)+",v1="+sign(secret, ts, []byte(body)))
	return h
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestWebhook_OfficialDocVector(t *testing.T) {
	c := newClient(t, Config{WebhookSecret: docSecret, Now: at(1667920421)})
	h := http.Header{}
	h.Set("Wave-Signature", docSignature)

	ev, err := c.ParseWebhook([]byte(docBody), h)
	if err != nil {
		t.Fatalf("official vector must verify: %v", err)
	}
	if ev.ID != "AE_ijzo7oGgrlM7" || ev.Type != pay.EventPaymentSucceeded {
		t.Fatalf("bad event: %+v", ev)
	}
	p := ev.Payment
	if p.ID != "cos-1b01sghpg100j" || p.Amount != pay.XOF(100) || p.Status != pay.StatusSucceeded ||
		p.TransactionID != "TCN4Y4ZC3FM" || p.Reference != "" || p.PaidAt.IsZero() {
		t.Fatalf("bad payment: %+v", p)
	}
}

func TestWebhook_Rejections(t *testing.T) {
	c := newClient(t, Config{WebhookSecret: docSecret, Now: at(1667920421)})
	h := http.Header{}
	h.Set("Wave-Signature", docSignature)

	// corps modifié
	if _, err := c.ParseWebhook([]byte(strings.Replace(docBody, `"100"`, `"1000000"`, 1)), h); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("tampered body: want ErrInvalidSignature, got %v", err)
	}
	// JSON re-sérialisé (cas classique : framework qui parse le body)
	var v any
	_ = json.Unmarshal([]byte(docBody), &v)
	compact, _ := json.Marshal(v)
	if _, err := c.ParseWebhook(compact, h); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("re-marshaled body: want ErrInvalidSignature, got %v", err)
	}
	// rejeu : horloge 10 min plus tard
	late := newClient(t, Config{WebhookSecret: docSecret, Now: at(1667920421 + 600)})
	if _, err := late.ParseWebhook([]byte(docBody), h); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("replay: want ErrInvalidSignature, got %v", err)
	}
	// aucun en-tête d'auth
	if _, err := c.ParseWebhook([]byte(docBody), http.Header{}); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("no auth: want ErrInvalidSignature, got %v", err)
	}
	// mauvais secret
	bad := newClient(t, Config{WebhookSecret: "other", Now: at(1667920421)})
	if _, err := bad.ParseWebhook([]byte(docBody), h); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("wrong secret: want ErrInvalidSignature, got %v", err)
	}
}

func TestWebhook_SecretRotationAcceptsAnyV1(t *testing.T) {
	c := newClient(t, Config{WebhookSecret: docSecret, Now: at(1667920421)})
	h := http.Header{}
	h.Set("Wave-Signature", "t=1667920421,v1=deadbeef,"+strings.SplitN(docSignature, ",", 2)[1])
	if _, err := c.ParseWebhook([]byte(docBody), h); err != nil {
		t.Fatalf("multiple v1: %v", err)
	}
}

func TestWebhook_SharedSecretMode(t *testing.T) {
	c := newClient(t, Config{WebhookSecret: "shared"})
	h := http.Header{}
	h.Set("Authorization", "Bearer shared")
	body := `{"id":"EV_1","type":"checkout.session.completed","data":{"id":"cos-1","amount":"500","currency":"XOF","payment_status":"succeeded","client_reference":"order-1"}}`
	ev, err := c.ParseWebhook([]byte(body), h)
	if err != nil || ev.Payment.Reference != "order-1" {
		t.Fatalf("shared secret: %v %+v", err, ev)
	}
	h.Set("Authorization", "Bearer wrong")
	if _, err := c.ParseWebhook([]byte(body), h); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("wrong shared secret: %v", err)
	}
}

func TestWebhook_FailedAttemptKeepsPending_AndIgnoresOthers(t *testing.T) {
	const now = 1700000000
	c := newClient(t, Config{WebhookSecret: "s", Now: at(now)})

	failed := `{"id":"EV_8bO0d7TwW6Eq","type":"checkout.session.payment_failed","data":{"id":"cos-18qq25rgr100a","payment_status":"failed","checkout_status":"failed","last_payment_error":{"code":"insufficient-funds","message":"Insufficient balance"}}}`
	ev, err := c.ParseWebhook([]byte(failed), signedHeader("s", now, failed))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != pay.EventPaymentFailed || ev.Payment.Status != pay.StatusPending ||
		ev.Payment.FailureCode != "insufficient-funds" || !ev.Payment.Amount.IsZero() {
		t.Fatalf("failed attempt must stay pending with failure info: %+v", ev)
	}

	other := `{"id":"AE_x","type":"merchant.payment_received","data":{"id":"T_1","amount":"990"}}`
	if _, err := c.ParseWebhook([]byte(other), signedHeader("s", now, other)); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("other events must be ignored, got %v", err)
	}
}

func TestMapStatus(t *testing.T) {
	cases := []struct {
		checkout, payment string
		want              pay.Status
	}{
		{"open", "processing", pay.StatusPending},
		{"complete", "succeeded", pay.StatusSucceeded},
		{"expired", "processing", pay.StatusExpired},
		{"expired", "cancelled", pay.StatusExpired},
		{"open", "cancelled", pay.StatusFailed},
		{"failed", "failed", pay.StatusPending},
	}
	for _, tc := range cases {
		if got := mapStatus(tc.checkout, tc.payment); got != tc.want {
			t.Errorf("mapStatus(%q,%q)=%s want %s", tc.checkout, tc.payment, got, tc.want)
		}
	}
}

func TestCreateCheckout(t *testing.T) {
	const now = 1700000000
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/checkout/sessions" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer wave_sn_test_key" {
			t.Errorf("bad auth header %q", r.Header.Get("Authorization"))
		}
		gotBody, _ = io.ReadAll(r.Body)
		// la signature de requête doit être vérifiable avec le signing secret
		want := "t=" + itoa(now) + ",v1=" + sign("wave_sn_AKS_test", now, gotBody)
		if r.Header.Get("Wave-Signature") != want {
			t.Errorf("request signature mismatch:\n got %q\nwant %q", r.Header.Get("Wave-Signature"), want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cos-abc","amount":"1000","currency":"XOF","checkout_status":"open","payment_status":"processing","wave_launch_url":"https://pay.wave.com/c/cos-abc","when_expires":"2026-12-09T10:13:04Z"}`)
	}))
	defer srv.Close()

	c := newClient(t, Config{BaseURL: srv.URL, SigningSecret: "wave_sn_AKS_test", Now: at(now)})
	co, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference:       "order-42",
		Amount:          pay.XOF(1000),
		SuccessURL:      "https://shop.example/ok",
		CancelURL:       "https://shop.example/ko",
		RestrictToPhone: "+221771234567",
	})
	if err != nil {
		t.Fatal(err)
	}
	if co.ID != "cos-abc" || co.URL != "https://pay.wave.com/c/cos-abc" || co.ExpiresAt.IsZero() || co.Provider != "wave" {
		t.Fatalf("bad checkout: %+v", co)
	}
	var sent map[string]string
	_ = json.Unmarshal(gotBody, &sent)
	want := map[string]string{
		"amount": "1000", "currency": "XOF", "client_reference": "order-42",
		"restrict_payer_mobile": "+221771234567",
		"success_url":           "https://shop.example/ok", "error_url": "https://shop.example/ko",
	}
	for k, v := range want {
		if sent[k] != v {
			t.Errorf("body[%s]=%q want %q", k, sent[k], v)
		}
	}
}

func TestCreateCheckout_Validation(t *testing.T) {
	c := newClient(t, Config{})
	_, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference: "o1", Amount: pay.XOF(1000), SuccessURL: "http://insecure", CancelURL: "https://x/ko",
	})
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("want https error, got %v", err)
	}
}

func TestErrors(t *testing.T) {
	status := 400
	body := `{"error_code":"request-validation-error","error_message":"invalid phone"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := newClient(t, Config{BaseURL: srv.URL})

	_, err := c.GetPayment(context.Background(), "cos-1")
	var pe *pay.Error
	if !errors.As(err, &pe) || pe.Code != "request-validation-error" || pe.Retryable || pe.Message != "invalid phone" {
		t.Fatalf("400: %+v", err)
	}

	status, body = 503, `{"error":{"code":"service-unavailable","message":"maintenance","httpcode":503}}`
	_, err = c.GetPayment(context.Background(), "cos-1")
	if !errors.As(err, &pe) || !pe.Retryable || pe.Code != "service-unavailable" {
		t.Fatalf("503 must be retryable: %+v", err)
	}

	status, body = 404, `{"error_code":"checkout-session-not-found"}`
	if _, err = c.GetPayment(context.Background(), "cos-x"); !errors.Is(err, pay.ErrNotFound) {
		t.Fatalf("404 must wrap ErrNotFound: %v", err)
	}
}

func TestRefundAndExpire(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := newClient(t, Config{BaseURL: srv.URL})

	part := pay.XOF(500)
	if err := c.Refund(context.Background(), "cos-1", &part); !errors.Is(err, pay.ErrUnsupported) {
		t.Fatalf("partial refund: want ErrUnsupported, got %v", err)
	}
	if err := c.Refund(context.Background(), "cos-1", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Expire(context.Background(), "cos-2"); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST /v1/checkout/sessions/cos-1/refund", "POST /v1/checkout/sessions/cos-2/expire"}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Fatalf("paths=%v want %v", paths, want)
	}
}

func TestFindByReference(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/checkout/sessions/search" || r.URL.Query().Get("client_reference") != "order 1" {
			t.Errorf("bad request %s", r.URL.String())
		}
		_, _ = io.WriteString(w, `{"result":[{"id":"cos-1","amount":"1000","currency":"XOF","client_reference":"order 1","checkout_status":"complete","payment_status":"succeeded","when_completed":"2026-12-08T10:15:32Z"}]}`)
	}))
	defer srv.Close()
	c := newClient(t, Config{BaseURL: srv.URL})
	ps, err := c.FindByReference(context.Background(), "order 1")
	if err != nil || len(ps) != 1 || ps[0].Status != pay.StatusSucceeded || ps[0].Reference != "order 1" {
		t.Fatalf("%v %+v", err, ps)
	}
}

func TestPayout(t *testing.T) {
	var keys []string
	var sent map[string]string
	status, resp := 200, `{"id":"pt-185b5e4b8100c","currency":"XOF","receive_amount":"5000","fee":"50","mobile":"+221771234567","name":"Fatou Ndiaye","client_reference":"po-1","status":"succeeded","timestamp":"2026-12-08T17:17:11Z"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/payout" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp)
	}))
	defer srv.Close()
	c := newClient(t, Config{BaseURL: srv.URL})

	req := pay.PayoutRequest{
		Reference: "po-1", Amount: pay.XOF(5000), Description: strings.Repeat("é", 60),
		Recipient: pay.Recipient{Account: "+221771234567", Name: "Fatou Ndiaye"},
	}
	po, err := c.Payout(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if po.ID != "pt-185b5e4b8100c" || po.Status != pay.PayoutSucceeded || po.Amount != pay.XOF(5000) ||
		po.Fee != pay.XOF(50) || po.Reference != "po-1" || po.CreatedAt.IsZero() {
		t.Fatalf("bad payout: %+v", po)
	}
	if sent["receive_amount"] != "5000" || sent["mobile"] != "+221771234567" || sent["client_reference"] != "po-1" ||
		sent["name"] != "Fatou Ndiaye" || len([]rune(sent["payment_reason"])) != 40 {
		t.Fatalf("bad body: %v", sent)
	}

	// idempotence : même Reference → même clé (format UUID) ; autre Reference → autre clé
	_, _ = c.Payout(context.Background(), req)
	req2 := req
	req2.Reference = "po-2"
	_, _ = c.Payout(context.Background(), req2)
	if keys[0] != keys[1] || keys[0] == keys[2] || len(keys[0]) != 36 || strings.Count(keys[0], "-") != 4 {
		t.Fatalf("idempotency keys: %v", keys)
	}

	// échec métier
	resp = `{"id":"pt-9","currency":"XOF","receive_amount":"5000","mobile":"+221771234567","status":"failed","payout_error":{"error_code":"insufficient-funds","error_message":"Not enough balance"}}`
	po, err = c.Payout(context.Background(), req)
	if err != nil || po.Status != pay.PayoutFailed || po.FailureCode != "insufficient-funds" {
		t.Fatalf("failed payout: %v %+v", err, po)
	}

	// validations
	bad := req
	bad.Recipient.Account = "771234567"
	if _, err := c.Payout(context.Background(), bad); err == nil {
		t.Fatal("non-E.164 recipient must be rejected")
	}
}

func TestGetPayoutAndStatusMapping(t *testing.T) {
	for in, want := range map[string]pay.PayoutStatus{
		"succeeded": pay.PayoutSucceeded, "failed": pay.PayoutFailed,
		"reversed": pay.PayoutReversed, "processing": pay.PayoutPending,
	} {
		if got := mapPayoutStatus(in); got != want {
			t.Errorf("%q → %s want %s", in, got, want)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/payout/pt-1" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"id":"pt-1","currency":"XOF","receive_amount":"15000","fee":"150","status":"processing"}`)
	}))
	defer srv.Close()
	po, err := newClient(t, Config{BaseURL: srv.URL}).GetPayout(context.Background(), "pt-1")
	if err != nil || po.Status != pay.PayoutPending || po.Amount != pay.XOF(15000) {
		t.Fatalf("%v %+v", err, po)
	}
}

func TestCreateCheckout_RejectsSplits(t *testing.T) {
	c := newClient(t, Config{})
	_, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference: "o", Amount: pay.XOF(1000), SuccessURL: "https://x/ok", CancelURL: "https://x/ko",
		Splits: []pay.Split{{Role: pay.SplitSeller, Account: "a", Amount: pay.XOF(900)}, {Role: pay.SplitPlatform, Amount: pay.XOF(100)}},
	})
	if !errors.Is(err, pay.ErrUnsupported) {
		t.Fatalf("splits must not be silently dropped: %v", err)
	}
}

func TestFindPayoutByReference(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/payouts/search" {
			t.Errorf("path %s", r.URL.Path)
		}
		gotQuery = r.URL.Query().Get("client_reference")
		_, _ = io.WriteString(w, `{"result":[
		 {"id":"pt-1","currency":"XOF","receive_amount":"5000","fee":"50","client_reference":"po:order-1:s1","status":"processing"},
		 {"id":"pt-2","currency":"XOF","receive_amount":"5000","fee":"50","client_reference":"po:order-1:s1","status":"succeeded"}]}`)
	}))
	defer srv.Close()
	c := newClient(t, Config{BaseURL: srv.URL})

	pos, err := c.FindPayoutByReference(context.Background(), "po:order-1:s1")
	if err != nil || gotQuery != "po:order-1:s1" || len(pos) != 2 ||
		pos[0].Status != pay.PayoutPending || pos[1].Status != pay.PayoutSucceeded || pos[1].ID != "pt-2" {
		t.Fatalf("%v q=%q %+v", err, gotQuery, pos)
	}
	if _, err := c.FindPayoutByReference(context.Background(), ""); err == nil {
		t.Fatal("empty reference must be rejected")
	}
}
