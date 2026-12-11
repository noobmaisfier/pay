package adyen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adyen/adyen-go-api-library/v21/src/hmacvalidator"
	"github.com/adyen/adyen-go-api-library/v21/src/webhook"
	"github.com/noobmaisfier/pay"
)

// Clé et vecteur de test publiés dans les tests du SDK officiel Adyen.
const (
	hmacKey      = "DFB1EB5485895CFA84146406857104ABB4CBCABDC8AAF103A624C8F6A3EAAB00"
	officialSign = "ipnxGCaUZ4l8TUW75a71/ghd2Fe5ffvX0pV4TLTntIc="
)

func newClient(t *testing.T, h http.Handler, mod func(*Config)) *Client {
	t.Helper()
	cfg := Config{APIKey: "test_api_key", MerchantAccount: "ShopMerchantTest", HMACKey: hmacKey}
	if h != nil {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		cfg.CheckoutEndpoint = srv.URL + "/checkout/v71"
	}
	if mod != nil {
		mod(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ---- webhooks --------------------------------------------------------------

type item struct {
	psp, event, success, reference, original, action string
	value                                            int64
	currency, reason                                 string
	badSignature, noSignature                        bool
}

func (i item) json(t *testing.T) string {
	t.Helper()
	if i.currency == "" {
		i.currency = "EUR"
	}
	it := webhook.NotificationRequestItem{
		Amount:              webhook.Amount{Currency: i.currency, Value: i.value},
		EventCode:           i.event,
		MerchantAccountCode: "ShopMerchantTest",
		MerchantReference:   i.reference,
		OriginalReference:   i.original,
		PspReference:        i.psp,
		Success:             i.success,
	}
	sig, err := hmacvalidator.CalculateHmac(it, hmacKey)
	if err != nil {
		t.Fatal(err)
	}
	extra := fmt.Sprintf(`"hmacSignature":%q`, sig)
	if i.badSignature {
		extra = `"hmacSignature":"AAAA"`
	}
	if i.noSignature {
		extra = `"expiryDate":"03/2030"`
	}
	if i.action != "" {
		extra += fmt.Sprintf(`,"modification.action":%q`, i.action)
	}
	return fmt.Sprintf(`{"NotificationRequestItem":{"additionalData":{%s},"amount":{"currency":%q,"value":%d},"eventCode":%q,"eventDate":"2026-12-08T10:15:32+01:00","merchantAccountCode":"ShopMerchantTest","merchantReference":%q,"originalReference":%q,"paymentMethod":"visa","pspReference":%q,"reason":%q,"success":%q}}`,
		extra, i.currency, i.value, i.event, i.reference, i.original, i.psp, i.reason, i.success)
}

func body(t *testing.T, items ...item) []byte {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.json(t)
	}
	return []byte(`{"live":"false","notificationItems":[` + strings.Join(parts, ",") + `]}`)
}

func TestHMAC_MatchesOfficialSDKVector(t *testing.T) {
	// garde-fou : notre façon de construire les items signe comme l'exemple officiel du SDK
	it := webhook.NotificationRequestItem{
		Amount: webhook.Amount{Currency: "EUR", Value: 1000}, EventCode: "EVENT",
		MerchantAccountCode: "merchantAccount", MerchantReference: "reference",
		OriginalReference: "originalReference", PspReference: "pspReference", Success: "true",
	}
	got, err := hmacvalidator.CalculateHmac(it, hmacKey)
	if err != nil || got != officialSign {
		t.Fatalf("got %q err=%v want %q", got, err, officialSign)
	}
}

func TestWebhook_Succeeded(t *testing.T) {
	c := newClient(t, nil, nil)
	ev, err := c.ParseWebhook(body(t, item{psp: "8535", event: "AUTHORISATION", success: "true", reference: "order-42", value: 5000}), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := ev.Payment
	if ev.Type != pay.EventPaymentSucceeded || ev.ID != "8535:AUTHORISATION:true" || ev.Provider != "adyen" ||
		p.Status != pay.StatusSucceeded || p.Reference != "order-42" || p.Amount != pay.EUR(5000) ||
		p.ID != "8535" || p.TransactionID != "8535" || p.PaidAt.IsZero() {
		t.Fatalf("bad event: %+v", ev)
	}
}

func TestWebhook_FailedAttemptStaysPending(t *testing.T) {
	c := newClient(t, nil, nil)
	ev, err := c.ParseWebhook(body(t, item{psp: "9", event: "AUTHORISATION", success: "false", reference: "order-42", value: 5000, reason: "Refused"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != pay.EventPaymentFailed || ev.Payment.Status != pay.StatusPending ||
		ev.Payment.FailureCode != "refused" || ev.Payment.FailureMessage != "Refused" {
		t.Fatalf("failed attempt must stay pending: %+v", ev)
	}
}

func TestWebhook_SignatureAndAuthRejections(t *testing.T) {
	c := newClient(t, nil, nil)
	good := item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o1", value: 5000}

	if _, err := c.ParseWebhook(body(t, item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o1", value: 5000, badSignature: true}), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("bad hmac: %v", err)
	}
	if _, err := c.ParseWebhook(body(t, item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o1", value: 5000, noSignature: true}), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("missing hmac: %v", err)
	}
	// montant modifié après signature
	tampered := strings.Replace(string(body(t, good)), `"value":5000`, `"value":1`, 1)
	if _, err := c.ParseWebhook([]byte(tampered), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("tampered amount: %v", err)
	}
	// un événement qu'on ignore doit quand même être authentifié
	if _, err := c.ParseWebhook(body(t, item{psp: "1", event: "REPORT_AVAILABLE", success: "true", reference: "r", badSignature: true}), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("ignored events must still be authenticated: %v", err)
	}
	// mauvaise clé côté serveur
	other, _ := New(Config{APIKey: "k", MerchantAccount: "m", HMACKey: strings.Repeat("AB", 32)})
	if _, err := other.ParseWebhook(body(t, good), nil); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("wrong key: %v", err)
	}
	// clé non configurée
	nokey, _ := New(Config{APIKey: "k", MerchantAccount: "m"})
	if _, err := nokey.ParseWebhook(body(t, good), nil); err == nil || errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("missing HMACKey is a config error: %v", err)
	}
}

func TestWebhook_BasicAuth(t *testing.T) {
	c := newClient(t, nil, func(c *Config) { c.WebhookUsername, c.WebhookPassword = "adyen", "s3cret" })
	b := body(t, item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o1", value: 5000})

	h := http.Header{}
	if _, err := c.ParseWebhook(b, h); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("missing basic auth: %v", err)
	}
	r, _ := http.NewRequest("POST", "/", nil)
	r.SetBasicAuth("adyen", "wrong")
	if _, err := c.ParseWebhook(b, r.Header); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("wrong password: %v", err)
	}
	r.SetBasicAuth("adyen", "s3cret")
	if _, err := c.ParseWebhook(b, r.Header); err != nil {
		t.Fatalf("valid basic auth: %v", err)
	}
}

func TestWebhook_BatchIgnoredAndSingle(t *testing.T) {
	c := newClient(t, nil, nil)
	a := item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o1", value: 5000}
	b := item{psp: "2", event: "AUTHORISATION", success: "false", reference: "o2", value: 900, reason: "Refused"}
	cap := item{psp: "3", event: "CAPTURE", success: "true", reference: "o1", value: 5000}

	events, err := c.ParseWebhookBatch(body(t, a, cap, b), nil)
	if err != nil || len(events) != 2 || events[0].Payment.Reference != "o1" || events[1].Payment.Reference != "o2" {
		t.Fatalf("batch: %v %+v", err, events)
	}
	if _, err := c.ParseWebhook(body(t, a, b), nil); err == nil || !strings.Contains(err.Error(), "ParseWebhookBatch") {
		t.Fatalf("ParseWebhook with 2 events must point to ParseWebhookBatch: %v", err)
	}
	if _, err := c.ParseWebhookBatch(body(t, cap), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("CAPTURE only must be ignored: %v", err)
	}
	if _, err := c.ParseWebhookBatch([]byte(`{"live":"false","notificationItems":[]}`), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("empty must be ignored: %v", err)
	}
	if _, err := c.ParseWebhookBatch([]byte(`not json`), nil); err == nil || errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("garbage must be a parse error: %v", err)
	}
}

func TestWebhookHandler_EndToEnd_AcceptedAck(t *testing.T) {
	c := newClient(t, nil, nil)
	var got []string
	h := &pay.WebhookHandler{
		Resolve: func(*http.Request) (pay.Provider, error) { return c, nil },
		OnEvent: func(_ context.Context, e *pay.Event) error { got = append(got, e.Payment.Reference); return nil },
	}
	do := func(b []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/webhooks/adyen", strings.NewReader(string(b))))
		return rec
	}
	rec := do(body(t,
		item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o1", value: 5000},
		item{psp: "2", event: "AUTHORISATION", success: "false", reference: "o2", value: 900}))
	if rec.Code != 200 || rec.Body.String() != "[accepted]" || strings.Join(got, ",") != "o1,o2" {
		t.Fatalf("%d %q %v", rec.Code, rec.Body.String(), got)
	}
	// événement non géré : toujours "[accepted]" pour qu'Adyen ne rejoue pas
	rec = do(body(t, item{psp: "3", event: "REPORT_AVAILABLE", success: "true", reference: "r"}))
	if rec.Code != 200 || rec.Body.String() != "[accepted]" {
		t.Fatalf("unhandled event must be acked: %d %q", rec.Code, rec.Body.String())
	}
	rec = do(body(t, item{psp: "4", event: "AUTHORISATION", success: "true", reference: "o3", value: 1, badSignature: true}))
	if rec.Code != 401 {
		t.Fatalf("forged webhook: %d", rec.Code)
	}
}

// ---- API -------------------------------------------------------------------

func TestCreateCheckout(t *testing.T) {
	var gotReq map[string]any
	var path, apiKey, idem string
	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, apiKey, idem = r.Method+" "+r.URL.Path, r.Header.Get("X-Api-Key"), r.Header.Get("Idempotency-Key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"PL3F8A1B2C","url":"https://test.adyen.link/PL3F8A1B2C","status":"active","expiresAt":"2026-12-09T10:00:00Z","amount":{"currency":"EUR","value":5000},"merchantAccount":"ShopMerchantTest","reference":"order-42"}`)
	}), func(c *Config) { c.LinkTTL = 48 * time.Hour })

	co, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference: "order-42", Amount: pay.EUR(5000), Description: "Abonnement Pro",
		SuccessURL: "https://shop/ok", CancelURL: "https://shop/ko",
		CustomerEmail: "a@b.sn", Metadata: map[string]string{"tenant": "t1"}, IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if co.ID != "PL3F8A1B2C" || co.URL != "https://test.adyen.link/PL3F8A1B2C" || co.ExpiresAt.IsZero() || co.Provider != "adyen" {
		t.Fatalf("bad checkout: %+v", co)
	}
	if path != "POST /checkout/v71/paymentLinks" || apiKey != "test_api_key" || idem != "idem-1" {
		t.Fatalf("path=%q key=%q idem=%q", path, apiKey, idem)
	}
	amt := gotReq["amount"].(map[string]any)
	if amt["currency"] != "EUR" || amt["value"].(float64) != 5000 || gotReq["merchantAccount"] != "ShopMerchantTest" ||
		gotReq["reference"] != "order-42" || gotReq["returnUrl"] != "https://shop/ok" ||
		gotReq["description"] != "Abonnement Pro" || gotReq["shopperEmail"] != "a@b.sn" ||
		gotReq["metadata"].(map[string]any)["tenant"] != "t1" || gotReq["expiresAt"] == nil {
		t.Fatalf("bad request body: %v", gotReq)
	}
	if _, has := gotReq["cancelUrl"]; has {
		t.Fatal("Adyen has no cancel URL")
	}
}

func TestGetPaymentAndExpire(t *testing.T) {
	status := "active"
	var patched string
	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/checkout/v71/paymentLinks/PL1":
			_, _ = io.WriteString(w, `{"id":"PL1","url":"u","status":"`+status+`","amount":{"currency":"EUR","value":5000},"merchantAccount":"m","reference":"order-42"}`)
		case r.Method == "PATCH" && r.URL.Path == "/checkout/v71/paymentLinks/PL1":
			raw, _ := io.ReadAll(r.Body)
			patched = string(raw)
			_, _ = io.WriteString(w, `{"id":"PL1","url":"u","status":"expired","amount":{"currency":"EUR","value":5000},"merchantAccount":"m","reference":"order-42"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}), nil)

	for s, want := range map[string]pay.Status{
		"active": pay.StatusPending, "paymentPending": pay.StatusPending,
		"completed": pay.StatusSucceeded, "expired": pay.StatusExpired,
	} {
		status = s
		p, err := c.GetPayment(context.Background(), "PL1")
		if err != nil || p.Status != want || p.Reference != "order-42" || p.Amount != pay.EUR(5000) || p.ID != "PL1" {
			t.Errorf("status %q → %+v (%v) want %s", s, p, err, want)
		}
	}
	if err := c.Expire(context.Background(), "PL1"); err != nil || !strings.Contains(patched, `"status":"expired"`) {
		t.Fatalf("expire: %v body=%q", err, patched)
	}
}

func TestErrors(t *testing.T) {
	status := 422
	body := `{"status":422,"errorCode":"130","message":"Required field 'reference' is not provided.","errorType":"validation"}`
	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}), nil)
	req := pay.CheckoutRequest{Reference: "o", Amount: pay.EUR(100), SuccessURL: "https://x/ok", CancelURL: "https://x/ko"}

	_, err := c.CreateCheckout(context.Background(), req)
	var pe *pay.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != 422 || pe.Retryable || pe.Message == "" {
		t.Fatalf("422 must be a non-retryable pay.Error: %#v", err)
	}
	t.Logf("422 mapped to: code=%q msg=%q", pe.Code, pe.Message)

	status, body = 503, `{"status":503,"errorCode":"000","message":"Service unavailable"}`
	if _, err = c.CreateCheckout(context.Background(), req); !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("503 must be retryable: %#v", err)
	}
	status, body = 404, `{"status":404,"errorCode":"000","message":"Payment link not found"}`
	if _, err = c.GetPayment(context.Background(), "PLX"); !errors.Is(err, pay.ErrNotFound) {
		t.Fatalf("404 must wrap ErrNotFound: %v", err)
	}
}

func TestRefund(t *testing.T) {
	var calls []string
	var bodies []map[string]any
	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		var b map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"merchantAccount":"ShopMerchantTest","pspReference":"RF1","paymentPspReference":"8535","status":"received"}`)
	}), nil)

	if err := c.Refund(context.Background(), "8535", nil); err != nil {
		t.Fatal(err)
	}
	part := pay.EUR(1500)
	if err := c.Refund(context.Background(), "8535", &part); err != nil {
		t.Fatal(err)
	}
	if calls[0] != "POST /checkout/v71/payments/8535/reversals" || calls[1] != "POST /checkout/v71/payments/8535/refunds" {
		t.Fatalf("calls=%v", calls)
	}
	if bodies[0]["merchantAccount"] != "ShopMerchantTest" {
		t.Fatalf("reversal body: %v", bodies[0])
	}
	amt := bodies[1]["amount"].(map[string]any)
	if amt["currency"] != "EUR" || amt["value"].(float64) != 1500 || bodies[1]["merchantAccount"] != "ShopMerchantTest" {
		t.Fatalf("refund body: %v", bodies[1])
	}
	if err := c.Refund(context.Background(), "", nil); err == nil {
		t.Fatal("empty PSP reference must be rejected")
	}
}

func TestNew_Validation(t *testing.T) {
	if _, err := New(Config{APIKey: "k"}); err == nil {
		t.Fatal("MerchantAccount required")
	}
	if _, err := New(Config{APIKey: "k", MerchantAccount: "m", Live: true}); err == nil || !strings.Contains(err.Error(), "LiveURLPrefix") {
		t.Fatalf("live requires prefix: %v", err)
	}
	c, err := New(Config{APIKey: "k", MerchantAccount: "m", Live: true, LiveURLPrefix: "abc-Company"})
	if err != nil {
		t.Fatal(err)
	}
	_ = c
}

func TestWebhook_Refunds(t *testing.T) {
	c := newClient(t, nil, nil)
	one := func(it item) *pay.Event {
		t.Helper()
		ev, err := c.ParseWebhook(body(t, it), nil)
		if err != nil {
			t.Fatalf("%s: %v", it.event, err)
		}
		return ev
	}
	ev := one(item{psp: "RF1", event: "REFUND", success: "true", reference: "order-42", original: "8535", value: 1500})
	if ev.Type != pay.EventRefundSucceeded || ev.Refund == nil || ev.Refund.ID != "RF1" ||
		ev.Refund.Amount != pay.EUR(1500) || ev.Payment.TransactionID != "8535" || ev.Payment.Reference != "order-42" {
		t.Fatalf("refund ok: %+v", ev)
	}
	ev = one(item{psp: "RF2", event: "REFUND", success: "false", reference: "order-42", original: "8535", value: 1500, reason: "Insufficient funds"})
	if ev.Type != pay.EventRefundFailed || ev.Refund.Reason != "Insufficient funds" {
		t.Fatalf("refund declined: %+v", ev)
	}
	ev = one(item{psp: "RF3", event: "REFUND_FAILED", success: "true", reference: "order-42", original: "8535", value: 1500})
	if ev.Type != pay.EventRefundFailed || ev.Payment.TransactionID != "8535" {
		t.Fatalf("REFUND_FAILED must be a failure even with success=true: %+v", ev)
	}
}

func TestWebhook_ChargebackLifecycle(t *testing.T) {
	c := newClient(t, nil, nil)
	one := func(code, success string) *pay.Event {
		t.Helper()
		ev, err := c.ParseWebhook(body(t, item{psp: "CB-" + code, event: code, success: success, reference: "order-42", original: "8535", value: 5000, reason: "Fraud"}), nil)
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		return ev
	}
	ev := one("NOTIFICATION_OF_CHARGEBACK", "true")
	if ev.Type != pay.EventDisputeOpened || ev.Dispute.FundsWithdrawn || ev.Dispute.ID != "8535" ||
		ev.Payment.TransactionID != "8535" || ev.Dispute.Amount != pay.EUR(5000) || ev.Dispute.Reason != "Fraud" {
		t.Fatalf("notification: %+v", ev)
	}
	if ev = one("CHARGEBACK", "true"); ev.Type != pay.EventDisputeOpened || !ev.Dispute.FundsWithdrawn {
		t.Fatalf("chargeback debits funds: %+v", ev)
	}
	if ev = one("CHARGEBACK_REVERSED", "true"); ev.Type != pay.EventDisputeWon || ev.Dispute.Status != pay.DisputeWon || ev.Dispute.FundsWithdrawn {
		t.Fatalf("reversed = won: %+v", ev)
	}
	if ev = one("SECOND_CHARGEBACK", "true"); ev.Type != pay.EventDisputeLost || !ev.Dispute.FundsWithdrawn {
		t.Fatalf("second chargeback = lost: %+v", ev)
	}
	// un renversement qui a échoué n'est pas une victoire
	if _, err := c.ParseWebhook(body(t, item{psp: "x", event: "CHARGEBACK_REVERSED", success: "false", reference: "o", original: "8535", value: 1}), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("failed reversal must be ignored: %v", err)
	}
}

func TestCreateCheckout_NativeSplits(t *testing.T) {
	var got map[string]any
	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"PL1","url":"https://test.adyen.link/PL1","status":"active","amount":{"currency":"EUR","value":10000},"merchantAccount":"m","reference":"order-1"}`)
	}), nil)
	req := pay.CheckoutRequest{
		Reference: "order-1", Amount: pay.EUR(10000), SuccessURL: "https://shop/ok", CancelURL: "https://shop/ko",
		Splits: []pay.Split{
			{Role: pay.SplitSeller, Account: "BA_seller1", Amount: pay.EUR(5000), Reference: "line-1"},
			{Role: pay.SplitSeller, Account: "BA_seller2", Amount: pay.EUR(4000), Reference: "line-2"},
			{Role: pay.SplitPlatform, Amount: pay.EUR(1000), Reference: "fee-1"},
		},
	}
	if !c.CanSplit(req.Splits) || c.CanSplit(nil) {
		t.Fatal("CanSplit")
	}
	if _, err := c.CreateCheckout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	sp, _ := got["splits"].([]any)
	if len(sp) != 3 {
		t.Fatalf("want 3 splits, got %v", got["splits"])
	}
	s0, s2 := sp[0].(map[string]any), sp[2].(map[string]any)
	if s0["type"] != "BalanceAccount" || s0["account"] != "BA_seller1" || s0["reference"] != "line-1" ||
		s0["amount"].(map[string]any)["value"].(float64) != 5000 {
		t.Fatalf("seller split: %v", s0)
	}
	if s2["type"] != "Commission" || s2["amount"].(map[string]any)["value"].(float64) != 1000 {
		t.Fatalf("commission split: %v", s2)
	}
	if _, has := s2["account"]; has {
		t.Fatalf("commission split must not carry an account: %v", s2)
	}
}

func manualClient(t *testing.T, h http.Handler) *Client {
	return newClient(t, h, func(c *Config) { c.ManualCapture = true })
}

func TestManualCapture_LinkIsCreatedWithManualCapture(t *testing.T) {
	var got map[string]any
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = nil
		_ = json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"PL1","url":"https://test.adyen.link/PL1","status":"active","amount":{"currency":"EUR","value":5000},"merchantAccount":"m","reference":"order-1"}`)
	})
	req := pay.CheckoutRequest{Reference: "order-1", Amount: pay.EUR(5000), SuccessURL: "https://shop/ok", CancelURL: "https://shop/ko"}

	if _, err := manualClient(t, h).CreateCheckout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got["manualCapture"] != true {
		t.Fatalf("manual capture client must set manualCapture: %v", got)
	}
	if _, err := newClient(t, h, nil).CreateCheckout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, has := got["manualCapture"]; has {
		t.Fatalf("default client must not set manualCapture: %v", got)
	}
}

func TestManualCapture_WebhookLifecycle(t *testing.T) {
	c := manualClient(t, nil)
	one := func(it item) *pay.Event {
		t.Helper()
		ev, err := c.ParseWebhook(body(t, it), nil)
		if err != nil {
			t.Fatalf("%s: %v", it.event, err)
		}
		return ev
	}

	// 1. le client paie : fonds réservés, pas encaissés
	ev := one(item{psp: "8535", event: "AUTHORISATION", success: "true", reference: "order-42", value: 5000})
	if ev.Type != pay.EventPaymentAuthorized || ev.Payment.Status != pay.StatusAuthorized ||
		ev.Payment.TransactionID != "8535" || !ev.Payment.PaidAt.IsZero() {
		t.Fatalf("authorized: %+v", ev)
	}
	if !pay.StatusPending.CanTransitionTo(ev.Payment.Status) {
		t.Fatal("pending → authorized must be a valid transition")
	}

	// 2. capture réussie : c'est ICI que l'argent est encaissé ; on retrouve le paiement par originalReference
	ev = one(item{psp: "CAP1", event: "CAPTURE", success: "true", reference: "order-42", original: "8535", value: 3000})
	if ev.Type != pay.EventPaymentSucceeded || ev.Payment.Status != pay.StatusSucceeded ||
		ev.Payment.TransactionID != "8535" || ev.Payment.Amount != pay.EUR(3000) || ev.Payment.PaidAt.IsZero() {
		t.Fatalf("captured: %+v", ev)
	}
	if !pay.StatusAuthorized.CanTransitionTo(ev.Payment.Status) {
		t.Fatal("authorized → succeeded must be valid")
	}

	// 3. échecs de capture : jamais un succès, et le statut ne bouge pas
	for _, it := range []item{
		{psp: "CAP2", event: "CAPTURE", success: "false", reference: "order-42", original: "8535", value: 3000, reason: "declined"},
		{psp: "CAP3", event: "CAPTURE_FAILED", success: "true", reference: "order-42", original: "8535", value: 3000},
	} {
		ev = one(it)
		if ev.Type != pay.EventPaymentCaptureFailed || ev.Payment.FailureCode != "capture_failed" || ev.Payment.TransactionID != "8535" {
			t.Fatalf("%s: %+v", it.event, ev)
		}
	}

	// 4. annulation et expiration de l'autorisation
	ev = one(item{psp: "C1", event: "CANCELLATION", success: "true", reference: "order-42", original: "8535", value: 5000})
	if ev.Type != pay.EventPaymentCanceled || ev.Payment.Status != pay.StatusCanceled {
		t.Fatalf("cancellation: %+v", ev)
	}
	ev = one(item{psp: "E1", event: "EXPIRE", success: "true", reference: "order-42", original: "8535", value: 2000})
	if ev.Type != pay.EventPaymentExpired || ev.Payment.Status != pay.StatusExpired || ev.Payment.TransactionID != "8535" {
		t.Fatalf("expire: %+v", ev)
	}
	if _, err := c.ParseWebhook(body(t, item{psp: "C2", event: "CANCELLATION", success: "false", reference: "o", original: "8535", value: 1}), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("failed cancellation must be ignored: %v", err)
	}
}

func TestAutoCapture_IgnoresCaptureButAlertsOnCaptureFailed(t *testing.T) {
	c := newClient(t, nil, nil) // capture automatique
	if _, err := c.ParseWebhook(body(t, item{psp: "CAP1", event: "CAPTURE", success: "true", reference: "o", original: "8535", value: 5000}), nil); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("CAPTURE in auto mode would double payment.succeeded: %v", err)
	}
	ev, err := c.ParseWebhook(body(t, item{psp: "CAP2", event: "CAPTURE_FAILED", success: "true", reference: "o", original: "8535", value: 5000}), nil)
	if err != nil || ev.Type != pay.EventPaymentCaptureFailed {
		t.Fatalf("a failed capture after a paid AUTHORISATION must raise an alert: %v %+v", err, ev)
	}
	// AUTHORISATION en mode automatique : succès direct, comme avant
	ev, _ = c.ParseWebhook(body(t, item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o", value: 5000}), nil)
	if ev.Type != pay.EventPaymentSucceeded {
		t.Fatalf("%+v", ev)
	}
}

func TestCancelOrRefundResult(t *testing.T) {
	c := newClient(t, nil, nil)
	one := func(it item) (*pay.Event, error) { return c.ParseWebhook(body(t, it), nil) }

	ev, err := one(item{psp: "R1", event: "CANCEL_OR_REFUND", success: "true", reference: "o", original: "8535", value: 5000, action: "refund"})
	if err != nil || ev.Type != pay.EventRefundSucceeded || ev.Refund == nil || ev.Refund.Amount != pay.EUR(5000) || ev.Payment.TransactionID != "8535" {
		t.Fatalf("refund: %v %+v", err, ev)
	}
	if ev, err = one(item{psp: "R2", event: "CANCEL_OR_REFUND", success: "false", reference: "o", original: "8535", value: 5000, action: "refund"}); err != nil || ev.Type != pay.EventRefundFailed {
		t.Fatalf("failed refund: %v %+v", err, ev)
	}
	if ev, err = one(item{psp: "R3", event: "CANCEL_OR_REFUND", success: "true", reference: "o", original: "8535", value: 5000, action: "cancel"}); err != nil ||
		ev.Type != pay.EventPaymentCanceled || ev.Payment.Status != pay.StatusCanceled || ev.Refund != nil {
		t.Fatalf("cancel: %v %+v", err, ev)
	}
	// action absente : on n'invente rien
	if _, err = one(item{psp: "R4", event: "CANCEL_OR_REFUND", success: "true", reference: "o", original: "8535", value: 5000}); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("unknown action must be ignored: %v", err)
	}
}

func TestCaptureAndVoid_Requests(t *testing.T) {
	type call struct {
		path, idem string
		body       map[string]any
	}
	var calls []call
	c := manualClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		calls = append(calls, call{r.Method + " " + r.URL.Path, r.Header.Get("Idempotency-Key"), b})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"merchantAccount":"ShopMerchantTest","pspReference":"MOD1","paymentPspReference":"8535","status":"received"}`)
	}))

	if err := c.Capture(context.Background(), pay.CaptureRequest{PaymentID: "8535", Amount: pay.EUR(3000), Reference: "cap-order-42-1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Void(context.Background(), "8535", "void-order-42"); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 200)
	if err := c.Capture(context.Background(), pay.CaptureRequest{PaymentID: "8535", Amount: pay.EUR(1), Reference: long}); err != nil {
		t.Fatal(err)
	}

	cp := calls[0]
	amt := cp.body["amount"].(map[string]any)
	if cp.path != "POST /checkout/v71/payments/8535/captures" || amt["value"].(float64) != 3000 || amt["currency"] != "EUR" ||
		cp.body["merchantAccount"] != "ShopMerchantTest" || cp.body["reference"] != "cap-order-42-1" || cp.idem != "pay-capture:cap-order-42-1" {
		t.Fatalf("capture request: %+v", cp)
	}
	vd := calls[1]
	if vd.path != "POST /checkout/v71/payments/8535/cancels" || vd.body["merchantAccount"] != "ShopMerchantTest" ||
		vd.body["reference"] != "void-order-42" || vd.idem != "pay-void:void-order-42" {
		t.Fatalf("void request: %+v", vd)
	}
	if k := calls[2].idem; len(k) > 64 || k == "" {
		t.Fatalf("idempotency key must be bounded to 64 chars, got %d", len(k))
	}

	// refus locaux : jamais d'appel réseau pour une requête incomplète
	n := len(calls)
	for name, req := range map[string]pay.CaptureRequest{
		"no payment": {Amount: pay.EUR(1), Reference: "r"},
		"no amount":  {PaymentID: "8535", Reference: "r"},
		"no ref":     {PaymentID: "8535", Amount: pay.EUR(1)},
	} {
		if err := c.Capture(context.Background(), req); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	if err := c.Void(context.Background(), "", "r"); err == nil {
		t.Error("void without psp must be rejected")
	}
	if len(calls) != n {
		t.Fatal("invalid requests must not reach Adyen")
	}
}

func TestName_Override(t *testing.T) {
	c := newClient(t, nil, func(c *Config) { c.Name = "adyen-manual"; c.ManualCapture = true })
	if c.Name() != "adyen-manual" {
		t.Fatal(c.Name())
	}
	ev, err := c.ParseWebhook(body(t, item{psp: "1", event: "AUTHORISATION", success: "true", reference: "o", value: 5000}), nil)
	if err != nil || ev.Provider != "adyen-manual" || ev.Payment.Provider != "adyen-manual" {
		t.Fatalf("%v %+v", err, ev)
	}
	r := pay.NewRouter(c, newClient(t, nil, nil)) // deux clients Adyen dans le même routeur
	if _, err := r.Provider("adyen"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Provider("adyen-manual"); err != nil {
		t.Fatal(err)
	}
}
