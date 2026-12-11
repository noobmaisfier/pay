package stripe

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/noobmaisfier/pay"
	stripe "github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"
)

const whSecret = "whsec_test_secret"

func signed(t time.Time, body string) http.Header {
	h := http.Header{}
	sig := hex.EncodeToString(webhook.ComputeSignature(t, []byte(body), whSecret))
	h.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", t.Unix(), sig))
	return h
}

func event(typ, object string) string {
	return fmt.Sprintf(`{"id":"evt_%s","object":"event","api_version":"2020-08-27","created":1700000000,"type":%q,"data":{"object":%s}}`,
		strings.ReplaceAll(typ, ".", "_"), typ, object)
}

const paidSession = `{"id":"cs_test_1","object":"checkout.session","amount_total":1000,"currency":"eur","client_reference_id":"order-1","payment_status":"paid","status":"complete","created":1699999000}`
const unpaidSession = `{"id":"cs_test_2","object":"checkout.session","amount_total":1000,"currency":"eur","client_reference_id":"order-2","payment_status":"unpaid","status":"complete","created":1699999000}`
const expiredSession = `{"id":"cs_test_3","object":"checkout.session","amount_total":1000,"currency":"eur","client_reference_id":"order-3","payment_status":"unpaid","status":"expired","created":1699999000}`

func newTestClient(t *testing.T, h http.Handler) *Client {
	t.Helper()
	cfg := Config{SecretKey: "sk_test_x", WebhookSecret: whSecret}
	if h != nil {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		cfg.Backends = stripe.NewBackendsWithConfig(&stripe.BackendConfig{
			URL:               stripe.String(srv.URL),
			MaxNetworkRetries: stripe.Int64(0),
		})
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseWebhook_Succeeded(t *testing.T) {
	c := newTestClient(t, nil)
	body := event("checkout.session.completed", paidSession)
	ev, err := c.ParseWebhook([]byte(body), signed(time.Now(), body))
	if err != nil {
		t.Fatal(err)
	}
	p := ev.Payment
	if ev.Type != pay.EventPaymentSucceeded || ev.ID != "evt_checkout_session_completed" ||
		p.ID != "cs_test_1" || p.Reference != "order-1" || p.Amount != pay.EUR(1000) ||
		p.Status != pay.StatusSucceeded || p.PaidAt.IsZero() {
		t.Fatalf("bad event: %+v", ev)
	}
}

func TestParseWebhook_Variants(t *testing.T) {
	c := newTestClient(t, nil)
	parse := func(typ, obj string) (*pay.Event, error) {
		body := event(typ, obj)
		return c.ParseWebhook([]byte(body), signed(time.Now(), body))
	}

	// completed mais pas encore payé (moyen asynchrone) → on attend async_payment_succeeded
	if _, err := parse("checkout.session.completed", unpaidSession); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("unpaid completed must be ignored: %v", err)
	}
	if ev, err := parse("checkout.session.async_payment_succeeded", paidSession); err != nil || ev.Type != pay.EventPaymentSucceeded {
		t.Fatalf("async succeeded: %v %+v", err, ev)
	}
	// échec asynchrone = tentative : reste pending
	if ev, err := parse("checkout.session.async_payment_failed", unpaidSession); err != nil ||
		ev.Type != pay.EventPaymentFailed || ev.Payment.Status != pay.StatusPending {
		t.Fatalf("async failed: %v %+v", err, ev)
	}
	if ev, err := parse("checkout.session.expired", expiredSession); err != nil ||
		ev.Type != pay.EventPaymentExpired || ev.Payment.Status != pay.StatusExpired {
		t.Fatalf("expired: %v %+v", err, ev)
	}
	if _, err := parse("customer.created", `{"id":"cus_1","object":"customer"}`); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("unrelated event must be ignored: %v", err)
	}
}

func TestParseWebhook_SignatureErrors(t *testing.T) {
	c := newTestClient(t, nil)
	body := event("checkout.session.completed", paidSession)

	if _, err := c.ParseWebhook([]byte(body+" "), signed(time.Now(), body)); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := c.ParseWebhook([]byte(body), http.Header{}); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("missing header: %v", err)
	}
	if _, err := c.ParseWebhook([]byte(body), signed(time.Now().Add(-time.Hour), body)); !errors.Is(err, pay.ErrInvalidSignature) {
		t.Fatalf("old timestamp: %v", err)
	}
}

func TestCreateCheckout(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/checkout/sessions" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		want := map[string]string{
			"mode":                                   "payment",
			"client_reference_id":                    "order-1",
			"success_url":                            "https://shop/ok",
			"cancel_url":                             "https://shop/ko",
			"customer_email":                         "a@b.sn",
			"metadata[pay_reference]":                "order-1",
			"metadata[tenant]":                       "t1",
			"line_items[0][quantity]":                "1",
			"line_items[0][price_data][currency]":    "eur",
			"line_items[0][price_data][unit_amount]": "1000",
			"line_items[0][price_data][product_data][name]": "Abonnement Pro",
		}
		for k, v := range want {
			if form.Get(k) != v {
				t.Errorf("form[%s]=%q want %q", k, form.Get(k), v)
			}
		}
		if r.Header.Get("Idempotency-Key") != "idem-1" {
			t.Errorf("idempotency key = %q", r.Header.Get("Idempotency-Key"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cs_test_1","object":"checkout.session","url":"https://checkout.stripe.com/c/pay/cs_test_1","expires_at":1700086400}`)
	}))

	co, err := c.CreateCheckout(context.Background(), pay.CheckoutRequest{
		Reference: "order-1", Amount: pay.EUR(1000), Description: "Abonnement Pro",
		SuccessURL: "https://shop/ok", CancelURL: "https://shop/ko",
		CustomerEmail: "a@b.sn", Metadata: map[string]string{"tenant": "t1"}, IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if co.ID != "cs_test_1" || !strings.HasPrefix(co.URL, "https://checkout.stripe.com/") || co.ExpiresAt.Unix() != 1700086400 {
		t.Fatalf("bad checkout: %+v", co)
	}
}

func TestGetPaymentAndNotFound(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/cs_missing") {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such checkout.session"}}`)
			return
		}
		_, _ = io.WriteString(w, paidSession)
	}))
	p, err := c.GetPayment(context.Background(), "cs_test_1")
	if err != nil || p.Status != pay.StatusSucceeded || p.Amount != pay.EUR(1000) {
		t.Fatalf("%v %+v", err, p)
	}
	_, err = c.GetPayment(context.Background(), "cs_missing")
	var pe *pay.Error
	if !errors.Is(err, pay.ErrNotFound) || !errors.As(err, &pe) || pe.Retryable {
		t.Fatalf("want non-retryable ErrNotFound, got %v", err)
	}
}

func TestRefund(t *testing.T) {
	var refundForm url.Values
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/checkout/sessions/"):
			_, _ = io.WriteString(w, `{"id":"cs_test_1","object":"checkout.session","currency":"eur","payment_intent":"pi_123"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			raw, _ := io.ReadAll(r.Body)
			refundForm, _ = url.ParseQuery(string(raw))
			_, _ = io.WriteString(w, `{"id":"re_1","object":"refund","status":"succeeded"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))

	part := pay.EUR(400)
	if err := c.Refund(context.Background(), "cs_test_1", &part); err != nil {
		t.Fatal(err)
	}
	if refundForm.Get("payment_intent") != "pi_123" || refundForm.Get("amount") != "400" {
		t.Fatalf("bad refund form: %v", refundForm)
	}
	refundForm = nil
	if err := c.Refund(context.Background(), "cs_test_1", nil); err != nil {
		t.Fatal(err)
	}
	if refundForm.Get("payment_intent") != "pi_123" || refundForm.Has("amount") {
		t.Fatalf("full refund must omit amount: %v", refundForm)
	}
	wrong := pay.XOF(400)
	if err := c.Refund(context.Background(), "cs_test_1", &wrong); err == nil {
		t.Fatal("currency mismatch must fail")
	}
}

func TestParseWebhook_Refunds(t *testing.T) {
	c := newTestClient(t, nil)
	parse := func(typ, obj string) (*pay.Event, error) {
		body := event(typ, obj)
		return c.ParseWebhook([]byte(body), signed(time.Now(), body))
	}
	ok := `{"id":"re_1","object":"refund","amount":400,"currency":"eur","payment_intent":"pi_123","status":"succeeded","reason":"requested_by_customer"}`
	ev, err := parse("refund.created", ok)
	if err != nil || ev.Type != pay.EventRefundSucceeded || ev.Refund == nil ||
		ev.Refund.ID != "re_1" || ev.Refund.Amount != pay.EUR(400) || ev.Refund.Reason != "requested_by_customer" ||
		ev.Payment.TransactionID != "pi_123" || ev.Payment.Provider != "stripe" {
		t.Fatalf("succeeded: %v %+v", err, ev)
	}
	failed := `{"id":"re_2","object":"refund","amount":400,"currency":"eur","payment_intent":"pi_123","status":"failed","failure_reason":"expired_or_canceled_card"}`
	if ev, err = parse("refund.updated", failed); err != nil || ev.Type != pay.EventRefundFailed || ev.Refund.Reason != "expired_or_canceled_card" {
		t.Fatalf("failed: %v %+v", err, ev)
	}
	pending := `{"id":"re_3","object":"refund","amount":400,"currency":"eur","payment_intent":"pi_123","status":"pending"}`
	if _, err = parse("refund.created", pending); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("pending must be ignored: %v", err)
	}
}

func TestParseWebhook_Disputes(t *testing.T) {
	c := newTestClient(t, nil)
	parse := func(typ, obj string) (*pay.Event, error) {
		body := event(typ, obj)
		return c.ParseWebhook([]byte(body), signed(time.Now(), body))
	}
	dp := func(status string) string {
		return `{"id":"dp_1","object":"dispute","amount":1000,"currency":"eur","payment_intent":"pi_123","charge":"ch_1","reason":"fraudulent","status":"` + status + `","evidence_details":{"due_by":1700500000}}`
	}

	ev, err := parse("charge.dispute.created", dp("needs_response"))
	if err != nil || ev.Type != pay.EventDisputeOpened || ev.Dispute.Status != pay.DisputeOpen ||
		!ev.Dispute.FundsWithdrawn || ev.Dispute.Amount != pay.EUR(1000) || ev.Dispute.Reason != "fraudulent" ||
		ev.Dispute.RespondBy.Unix() != 1700500000 || ev.Payment.TransactionID != "pi_123" {
		t.Fatalf("opened: %v %+v", err, ev)
	}
	// simple demande d'information : pas de débit
	if ev, err = parse("charge.dispute.created", dp("warning_needs_response")); err != nil || ev.Dispute.FundsWithdrawn {
		t.Fatalf("warning must not withdraw funds: %v %+v", err, ev)
	}
	if ev, err = parse("charge.dispute.closed", dp("won")); err != nil || ev.Type != pay.EventDisputeWon ||
		ev.Dispute.Status != pay.DisputeWon || ev.Dispute.FundsWithdrawn {
		t.Fatalf("won: %v %+v", err, ev)
	}
	if ev, err = parse("charge.dispute.closed", dp("lost")); err != nil || ev.Type != pay.EventDisputeLost ||
		!ev.Dispute.FundsWithdrawn {
		t.Fatalf("lost: %v %+v", err, ev)
	}
	if _, err = parse("charge.dispute.closed", dp("warning_closed")); !errors.Is(err, pay.ErrIgnoredEvent) {
		t.Fatalf("warning_closed ignored: %v", err)
	}
}

func TestParseWebhook_SucceededCarriesPaymentIntent(t *testing.T) {
	c := newTestClient(t, nil)
	obj := `{"id":"cs_test_1","object":"checkout.session","amount_total":1000,"currency":"eur","client_reference_id":"order-1","payment_status":"paid","status":"complete","payment_intent":"pi_123"}`
	body := event("checkout.session.completed", obj)
	ev, err := c.ParseWebhook([]byte(body), signed(time.Now(), body))
	if err != nil || ev.Payment.TransactionID != "pi_123" {
		t.Fatalf("TransactionID must carry the PaymentIntent: %v %+v", err, ev)
	}
}

func TestSplits_DestinationCharge(t *testing.T) {
	var form url.Values
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cs_1","object":"checkout.session","url":"https://checkout.stripe.com/c/pay/cs_1"}`)
	}))
	req := pay.CheckoutRequest{
		Reference: "order-1", Amount: pay.EUR(10000), SuccessURL: "https://shop/ok", CancelURL: "https://shop/ko",
		Splits: []pay.Split{
			{Role: pay.SplitSeller, Account: "acct_seller1", Amount: pay.EUR(9000)},
			{Role: pay.SplitPlatform, Amount: pay.EUR(1000)},
		},
	}
	if !c.CanSplit(req.Splits) {
		t.Fatal("one seller + platform must be splittable")
	}
	if _, err := c.CreateCheckout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if form.Get("payment_intent_data[transfer_data][destination]") != "acct_seller1" ||
		form.Get("payment_intent_data[application_fee_amount]") != "1000" ||
		form.Get("payment_intent_data[metadata][pay_reference]") != "order-1" {
		t.Fatalf("bad split form: %v", form)
	}

	// deux vendeurs : pas de split natif Stripe, refus explicite (pas d'abandon silencieux)
	two := req
	two.Splits = []pay.Split{
		{Role: pay.SplitSeller, Account: "acct_a", Amount: pay.EUR(5000)},
		{Role: pay.SplitSeller, Account: "acct_b", Amount: pay.EUR(4000)},
		{Role: pay.SplitPlatform, Amount: pay.EUR(1000)},
	}
	if c.CanSplit(two.Splits) {
		t.Fatal("two sellers must not be natively splittable on Stripe")
	}
	if _, err := c.CreateCheckout(context.Background(), two); !errors.Is(err, pay.ErrUnsupported) {
		t.Fatalf("want ErrUnsupported: %v", err)
	}
}

func TestPayout_Transfers(t *testing.T) {
	var form url.Values
	var idem string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transfers":
			raw, _ := io.ReadAll(r.Body)
			form, _ = url.ParseQuery(string(raw))
			idem = r.Header.Get("Idempotency-Key")
			_, _ = io.WriteString(w, `{"id":"tr_1","object":"transfer","amount":9000,"currency":"eur","reversed":false,"created":1700000000}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/transfers/tr_2":
			_, _ = io.WriteString(w, `{"id":"tr_2","object":"transfer","amount":500,"currency":"eur","reversed":true,"metadata":{"pay_reference":"po-9"}}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	po, err := c.Payout(context.Background(), pay.PayoutRequest{
		Reference: "po-1", Amount: pay.EUR(9000), Recipient: pay.Recipient{Account: "acct_seller1"},
		Description: "Commande order-1", Metadata: map[string]string{"transfer_group": "order-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if po.ID != "tr_1" || po.Status != pay.PayoutSucceeded || po.Amount != pay.EUR(9000) || po.Reference != "po-1" {
		t.Fatalf("bad payout: %+v", po)
	}
	if form.Get("destination") != "acct_seller1" || form.Get("amount") != "9000" || form.Get("currency") != "eur" ||
		form.Get("transfer_group") != "order-1" || form.Get("metadata[pay_reference]") != "po-1" || idem != "pay-payout-po-1" {
		t.Fatalf("bad transfer form: %v idem=%q", form, idem)
	}
	got, err := c.GetPayout(context.Background(), "tr_2")
	if err != nil || got.Status != pay.PayoutReversed || got.Reference != "po-9" {
		t.Fatalf("reversed transfer: %v %+v", err, got)
	}
	if _, err := c.Payout(context.Background(), pay.PayoutRequest{
		Reference: "po-2", Amount: pay.EUR(100), Recipient: pay.Recipient{Account: "+221771234567"},
	}); err == nil {
		t.Fatal("non-acct_ recipient must be rejected")
	}
}
