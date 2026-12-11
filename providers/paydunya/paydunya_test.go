package paydunya

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/noobmaisfier/pay"
)

const (
	master  = "wQzk9ZwR-Qq9m-0hD0-zpud-je5coGC3FHKW" // clé d'exemple de la doc PayDunya
	private = "test_private_rMIdJM3PLLhLjyArx9tF3VURAF5"
	token   = "IivOiOxGJuWhc5znlIiK"
)

func newClient(t *testing.T, srvURL string, mod func(*Config)) *Client {
	t.Helper()
	cfg := Config{MasterKey: master, PrivateKey: private, Token: token, StoreName: "Magasin le Choco", BaseURL: srvURL}
	if mod != nil {
		mod(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func checkAuthHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	for k, want := range map[string]string{
		"PAYDUNYA-MASTER-KEY": master, "PAYDUNYA-PRIVATE-KEY": private, "PAYDUNYA-TOKEN": token,
	} {
		if r.Header.Get(k) != want {
			t.Errorf("header %s=%q want %q", k, r.Header.Get(k), want)
		}
	}
}

func TestCreateCheckout(t *testing.T) {
	var path string
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		checkAuthHeaders(t, r)
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		_, _ = io.WriteString(w, `{"response_code":"00","response_text":"https://app.paydunya.com/checkout/invoice/ERtyuILouhhRHICF0HboN","description":"Checkout Invoice Created","token":"ERtyuILouhhRHICF0HboN"}`)
	}))
	defer srv.Close()

	c := newClient(t, srv.URL, func(c *Config) { c.CallbackURL = "https://api.shop/webhooks/paydunya" })
	co, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference: "order-42", Amount: pay.XOF(5000), Description: "Abonnement Pro",
		SuccessURL: "https://shop/ok", CancelURL: "https://shop/ko",
		CustomerEmail: "a@b.sn", Metadata: map[string]string{"tenant": "t1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != "POST /api/v1/checkout-invoice/create" {
		t.Fatalf("path=%s", path)
	}
	if co.ID != "ERtyuILouhhRHICF0HboN" || !strings.HasPrefix(co.URL, "https://app.paydunya.com/checkout/invoice/") {
		t.Fatalf("bad checkout %+v", co)
	}
	inv := sent["invoice"].(map[string]any)
	if inv["total_amount"].(float64) != 5000 || inv["description"] != "Abonnement Pro" ||
		inv["customer"].(map[string]any)["email"] != "a@b.sn" {
		t.Fatalf("bad invoice: %v", inv)
	}
	if sent["store"].(map[string]any)["name"] != "Magasin le Choco" {
		t.Fatalf("bad store: %v", sent["store"])
	}
	cd := sent["custom_data"].(map[string]any)
	if cd["pay_reference"] != "order-42" || cd["tenant"] != "t1" {
		t.Fatalf("bad custom_data: %v", cd)
	}
	act := sent["actions"].(map[string]any)
	if act["return_url"] != "https://shop/ok" || act["cancel_url"] != "https://shop/ko" ||
		act["callback_url"] != "https://api.shop/webhooks/paydunya" {
		t.Fatalf("bad actions: %v", act)
	}
}

func TestCreateCheckout_SandboxPathAndCurrency(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = io.WriteString(w, `{"response_code":"00","response_text":"https://x/sandbox-checkout/invoice/test_1","token":"test_1"}`)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, func(c *Config) { c.Sandbox = true })
	req := pay.CheckoutRequest{Reference: "o", Amount: pay.XOF(1000), SuccessURL: "https://x/ok", CancelURL: "https://x/ko"}
	if _, err := c.CreateCheckout(context.Background(), req); err != nil || path != "/sandbox-api/v1/checkout-invoice/create" {
		t.Fatalf("sandbox: %v path=%s", err, path)
	}
	req.Amount = pay.EUR(1000)
	if _, err := c.CreateCheckout(context.Background(), req); err == nil || !strings.Contains(err.Error(), "XOF") {
		t.Fatalf("non-XOF must be rejected: %v", err)
	}
}

func TestErrors(t *testing.T) {
	status, body := 200, `{"response_code":"1001","response_text":"Invalid master key"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, nil)
	req := pay.CheckoutRequest{Reference: "o", Amount: pay.XOF(1000), SuccessURL: "https://x/ok", CancelURL: "https://x/ko"}

	// HTTP 200 mais response_code != "00" : c'est une erreur
	_, err := c.CreateCheckout(context.Background(), req)
	var pe *pay.Error
	if !errors.As(err, &pe) || pe.Code != "1001" || pe.Message != "Invalid master key" || pe.Retryable {
		t.Fatalf("200 + bad code: %v", err)
	}
	status, body = 503, `<html>maintenance</html>`
	if _, err = c.CreateCheckout(context.Background(), req); !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("503 must be retryable: %v", err)
	}
	status, body = 200, `{"response_code":"1002","response_text":"Invoice not found"}`
	if _, err = c.GetPayment(context.Background(), "nope"); !errors.Is(err, pay.ErrNotFound) {
		t.Fatalf("not found: %v", err)
	}
}

const confirmCompleted = `{"response_code":"00","response_text":"Transaction Found","hash":"x",
 "invoice":{"token":"test_Jh2T8skw1j","total_amount":42300,"description":"Paiement"},
 "custom_data":{"pay_reference":"order-7","tenant":"t1"},
 "mode":"test","status":"completed","fail_reason":"","customer":{"name":"Alioune Faye"}}`

func TestGetPayment_StatusMapping(t *testing.T) {
	var resp string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuthHeaders(t, r)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/checkout-invoice/confirm/test_Jh2T8skw1j" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, resp)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, nil)

	resp = confirmCompleted
	p, err := c.GetPayment(context.Background(), "test_Jh2T8skw1j")
	if err != nil || p.Status != pay.StatusSucceeded || p.Amount != pay.XOF(42300) ||
		p.Reference != "order-7" || p.ID != "test_Jh2T8skw1j" {
		t.Fatalf("completed: %v %+v", err, p)
	}

	for status, want := range map[string]pay.Status{
		"pending": pay.StatusPending, "failed": pay.StatusPending,
		"cancelled": pay.StatusExpired, "canceled": pay.StatusExpired, "COMPLETED": pay.StatusSucceeded,
	} {
		resp = `{"response_code":"00","invoice":{"token":"test_Jh2T8skw1j","total_amount":"1000.00"},"status":"` + status + `","fail_reason":"Carte refusée"}`
		p, err := c.GetPayment(context.Background(), "test_Jh2T8skw1j")
		if err != nil || p.Status != want {
			t.Errorf("status %q → %v (%v), want %s", status, p, err, want)
		}
		if status == "failed" && (p.FailureCode != "failed" || p.FailureMessage != "Carte refusée") {
			t.Errorf("failed must carry failure info: %+v", p)
		}
	}
}

func hashOf(key string) string {
	c := &Client{cfg: Config{MasterKey: key}}
	return c.masterHash()
}

func ipn(hash, status, tok string) []byte {
	v := url.Values{}
	v.Set("data[response_code]", "00")
	v.Set("data[hash]", hash)
	v.Set("data[status]", status)
	v.Set("data[invoice][token]", tok)
	v.Set("data[invoice][total_amount]", "5000")
	v.Set("data[custom_data][pay_reference]", "order-7")
	v.Set("data[fail_reason]", "Solde insuffisant")
	return []byte(v.Encode())
}

func TestIPN_HashChecks(t *testing.T) {
	c := newClient(t, "http://unused.invalid", func(c *Config) { c.SkipIPNConfirm = true })

	if _, err := c.ParseWebhook(ipn(hashOf("autre-cle"), "completed", "tok1"), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("wrong hash: %v", err)
	}
	if _, err := c.ParseWebhook(ipn("", "completed", "tok1"), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("missing hash: %v", err)
	}
	ev, err := c.ParseWebhook(ipn(strings.ToUpper(hashOf(master)), "completed", "tok1"), nil)
	if err != nil {
		t.Fatalf("valid hash (case-insensitive): %v", err)
	}
	if ev.ID != "tok1:completed" || ev.Type != pay.EventPaymentSucceeded || ev.Payment.Reference != "order-7" ||
		ev.Payment.Amount != pay.XOF(5000) || ev.Payment.Status != pay.StatusSucceeded {
		t.Fatalf("bad event: %+v", ev)
	}
}

func TestIPN_StatusesWithoutConfirm(t *testing.T) {
	c := newClient(t, "http://unused.invalid", func(c *Config) { c.SkipIPNConfirm = true })
	h := hashOf(master)

	ev, err := c.ParseWebhook(ipn(h, "cancelled", "tok1"), nil)
	if err != nil || ev.Type != pay.EventPaymentExpired || ev.Payment.Status != pay.StatusExpired {
		t.Fatalf("cancelled: %v %+v", err, ev)
	}
	ev, err = c.ParseWebhook(ipn(h, "failed", "tok1"), nil)
	if err != nil || ev.Type != pay.EventPaymentFailed || ev.Payment.Status != pay.StatusPending ||
		ev.Payment.FailureMessage != "Solde insuffisant" {
		t.Fatalf("failed: %v %+v", err, ev)
	}
	if _, err = c.ParseWebhook(ipn(h, "pending", "tok1"), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("pending must be ignored: %v", err)
	}
}

func TestIPN_ConfirmedAgainstAPI(t *testing.T) {
	confirmStatus := "completed"
	down := false
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if down {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, `{"response_code":"00","invoice":{"token":"tok1","total_amount":5000},"custom_data":{"pay_reference":"order-7"},"status":"`+confirmStatus+`"}`)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, nil) // confirmation activée par défaut
	h := hashOf(master)

	// IPN et API d'accord
	ev, err := c.ParseWebhook(ipn(h, "completed", "tok1"), nil)
	if err != nil || ev.Payment.Status != pay.StatusSucceeded || calls != 1 {
		t.Fatalf("confirmed: %v %+v calls=%d", err, ev, calls)
	}

	// IPN forgé (hash valide car fuité) : l'API dit pending → rien n'est cru
	confirmStatus = "pending"
	if _, err = c.ParseWebhook(ipn(h, "completed", "tok1"), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("forged IPN must not be trusted: %v", err)
	}

	// l'API fait foi, pas l'IPN : IPN "failed" mais API "completed" → succès
	confirmStatus = "completed"
	if ev, err = c.ParseWebhook(ipn(h, "failed", "tok1"), nil); err != nil || ev.Type != pay.EventPaymentSucceeded {
		t.Fatalf("API is authoritative: %v %+v", err, ev)
	}

	// mauvais hash : aucun appel réseau déclenché
	before := calls
	if _, err = c.ParseWebhook(ipn(hashOf("x"), "completed", "tok1"), nil); !errors.Is(err, pay.ErrInvalidSignature) || calls != before {
		t.Fatalf("bad hash must not hit the API: %v calls %d→%d", err, before, calls)
	}

	// API indisponible → ErrTemporary (le handler répondra 503)
	down = true
	if _, err = c.ParseWebhook(ipn(h, "completed", "tok1"), nil); !errors.Is(err, pay.ErrTemporary) {
		t.Fatalf("confirm down must be ErrTemporary: %v", err)
	}
}

func TestNew_Validation(t *testing.T) {
	if _, err := New(Config{MasterKey: "a", PrivateKey: "b", Token: "c"}); err == nil {
		t.Fatal("StoreName required")
	}
	if _, err := New(Config{StoreName: "s"}); err == nil {
		t.Fatal("keys required")
	}
}

func payoutReq() pay.PayoutRequest {
	return pay.PayoutRequest{Reference: "po-1", Amount: pay.XOF(4500), Recipient: pay.Recipient{Account: "777969818"}}
}

func TestPayout_PER(t *testing.T) {
	var path string
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		checkAuthHeaders(t, r)
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		_, _ = io.WriteString(w, `{"response_code":"00","response_text":"Transfer completed","description":"Transfert effectué","transaction_id":"1b4Wgz9x"}`)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, func(c *Config) { c.Sandbox = true })

	po, err := c.Payout(context.Background(), payoutReq())
	if err != nil {
		t.Fatal(err)
	}
	if path != "POST /sandbox-api/v1/direct-pay/credit-account" ||
		sent["account_alias"] != "777969818" || sent["amount"].(float64) != 4500 {
		t.Fatalf("path=%s body=%v", path, sent)
	}
	if po.ID != "1b4Wgz9x" || po.Status != pay.PayoutSucceeded || po.Amount != pay.XOF(4500) || po.Reference != "po-1" {
		t.Fatalf("bad payout: %+v", po)
	}
}

func TestPayout_NeverRetryableWhenOutcomeUnknown(t *testing.T) {
	status, body := 500, `<html>oops</html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	c := newClient(t, srv.URL, nil)

	// 5xx : on ne sait pas si l'argent est parti
	_, err := c.Payout(context.Background(), payoutReq())
	var pe *pay.Error
	if !errors.As(err, &pe) || pe.Retryable || !errors.Is(err, pay.ErrAmbiguous) {
		t.Fatalf("5xx on payout must be non-retryable + ErrAmbiguous: %#v", err)
	}
	// réseau coupé : idem
	srv.Close()
	_, err = c.Payout(context.Background(), payoutReq())
	if !errors.As(err, &pe) || pe.Retryable || !errors.Is(err, pay.ErrAmbiguous) {
		t.Fatalf("network failure on payout must be ErrAmbiguous: %#v", err)
	}
}

func TestPayout_DeclinedIsNotAmbiguous(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"response_code":"1003","response_text":"Insufficient balance"}`)
	}))
	defer srv.Close()
	_, err := newClient(t, srv.URL, nil).Payout(context.Background(), payoutReq())
	var pe *pay.Error
	if !errors.As(err, &pe) || pe.Code != "1003" || errors.Is(err, pay.ErrAmbiguous) {
		t.Fatalf("explicit refusal is a clean failure, safe to fix and retry: %#v", err)
	}
}

func TestPayout_GetUnsupported_And_SplitsRejected(t *testing.T) {
	c := newClient(t, "http://unused.invalid", nil)
	if _, err := c.GetPayout(context.Background(), "x"); !errors.Is(err, pay.ErrUnsupported) {
		t.Fatalf("GetPayout: %v", err)
	}
	_, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference: "o", Amount: pay.XOF(1000), SuccessURL: "https://x/ok", CancelURL: "https://x/ko",
		Splits: []pay.Split{{Role: pay.SplitSeller, Account: "a", Amount: pay.XOF(900)}, {Role: pay.SplitPlatform, Amount: pay.XOF(100)}},
	})
	if !errors.Is(err, pay.ErrUnsupported) {
		t.Fatalf("splits must not be silently dropped: %v", err)
	}
	bad := payoutReq()
	bad.Amount = pay.EUR(100)
	if _, err := c.Payout(context.Background(), bad); err == nil {
		t.Fatal("non-XOF payout must be rejected")
	}
}
