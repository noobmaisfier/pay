package pay_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/noobmaisfier/pay"
)

type fake struct {
	name  string
	err   error
	calls int
}

func (f *fake) Name() string { return f.name }
func (f *fake) CreateCheckout(context.Context, pay.CheckoutRequest) (*pay.Checkout, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &pay.Checkout{Provider: f.name, ID: f.name + "-1", URL: "https://pay/" + f.name}, nil
}
func (f *fake) GetPayment(context.Context, string) (*pay.Payment, error) { return nil, pay.ErrNotFound }
func (f *fake) ParseWebhook(body []byte, h http.Header) (*pay.Event, error) {
	switch string(body) {
	case "bad-sig":
		return nil, pay.ErrInvalidSignature
	case "ignore":
		return nil, pay.ErrIgnoredEvent
	case "garbage":
		return nil, errors.New("decode")
	case "temp":
		return nil, fmt.Errorf("%w: confirm unreachable", pay.ErrTemporary)
	}
	return &pay.Event{ID: "ev1", Provider: f.name, Type: pay.EventPaymentSucceeded}, nil
}

func req(m pay.Money) pay.CheckoutRequest {
	return pay.CheckoutRequest{Reference: "o1", Amount: m, SuccessURL: "https://x/ok", CancelURL: "https://x/ko"}
}

func TestRouter_RulesAndFallback(t *testing.T) {
	retry := &pay.Error{Provider: "wave", Retryable: true}
	wave := &fake{name: "wave", err: retry}
	om := &fake{name: "orange"}
	stripe := &fake{name: "stripe"}
	r := pay.NewRouter(wave, om, stripe).
		Route(pay.Currency("XOF"), "wave", "orange").
		Default("stripe")

	co, err := r.CreateCheckout(context.Background(), req(pay.XOF(1000)))
	if err != nil || co.Provider != "orange" || wave.calls != 1 || stripe.calls != 0 {
		t.Fatalf("XOF must fall back wave→orange: %v %+v", err, co)
	}
	co, err = r.CreateCheckout(context.Background(), req(pay.EUR(1000)))
	if err != nil || co.Provider != "stripe" {
		t.Fatalf("EUR must go to stripe: %v %+v", err, co)
	}
}

func TestRouter_NoFallbackOnNonRetryable(t *testing.T) {
	wave := &fake{name: "wave", err: &pay.Error{Provider: "wave", Code: "request-validation-error"}}
	om := &fake{name: "orange"}
	r := pay.NewRouter(wave, om).Route(pay.Currency("XOF"), "wave", "orange")
	if _, err := r.CreateCheckout(context.Background(), req(pay.XOF(1000))); err == nil || om.calls != 0 {
		t.Fatalf("validation errors must not fall back: err=%v calls=%d", err, om.calls)
	}
}

func TestRouter_NoRuleAndValidation(t *testing.T) {
	r := pay.NewRouter(&fake{name: "wave"}).Route(pay.Currency("XOF"), "wave")
	if _, err := r.CreateCheckout(context.Background(), req(pay.EUR(100))); !errors.Is(err, pay.ErrNoProvider) {
		t.Fatalf("want ErrNoProvider, got %v", err)
	}
	if _, err := r.CreateCheckout(context.Background(), pay.CheckoutRequest{}); err == nil {
		t.Fatal("invalid request must be rejected before routing")
	}
	if _, err := r.Provider("nope"); err == nil {
		t.Fatal("unknown provider must error")
	}
}

func TestWebhookHandler(t *testing.T) {
	p := &fake{name: "wave"}
	var got *pay.Event
	failing := false
	h := &pay.WebhookHandler{
		Resolve: func(r *http.Request) (pay.Provider, error) {
			if r.URL.Query().Get("p") == "none" {
				return nil, errors.New("unknown")
			}
			return p, nil
		},
		OnEvent: func(_ context.Context, e *pay.Event) error {
			got = e
			if failing {
				return errors.New("db down")
			}
			return nil
		},
	}
	do := func(method, target, body string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
		return rec.Code
	}
	if c := do("POST", "/w", "ok"); c != 200 || got == nil || got.ID != "ev1" {
		t.Fatalf("happy path: %d %+v", c, got)
	}
	if c := do("POST", "/w", "bad-sig"); c != 401 {
		t.Fatalf("bad signature: %d", c)
	}
	if c := do("POST", "/w", "ignore"); c != 200 {
		t.Fatalf("ignored: %d", c)
	}
	if c := do("POST", "/w", "garbage"); c != 400 {
		t.Fatalf("bad payload: %d", c)
	}
	if c := do("POST", "/w", "temp"); c != 503 {
		t.Fatalf("temporary failure: %d", c)
	}
	if c := do("POST", "/w?p=none", "ok"); c != 404 {
		t.Fatalf("unknown provider: %d", c)
	}
	if c := do("GET", "/w", ""); c != 405 {
		t.Fatalf("method: %d", c)
	}
	failing = true
	if c := do("POST", "/w", "ok"); c != 500 {
		t.Fatalf("handler failure must be 500 so the provider retries: %d", c)
	}
}

// batchFake : un seul webhook, plusieurs événements, et un corps d'ack imposé (Adyen).
type batchFake struct{ fake }

func (b *batchFake) ParseWebhookBatch(body []byte, _ http.Header) ([]*pay.Event, error) {
	switch string(body) {
	case "two":
		return []*pay.Event{{ID: "a"}, {ID: "b"}}, nil
	case "none":
		return nil, pay.ErrIgnoredEvent
	case "bad-sig":
		return nil, pay.ErrInvalidSignature
	}
	return nil, errors.New("decode")
}
func (b *batchFake) WebhookAck() []byte { return []byte("[accepted]") }

func TestWebhookHandler_BatchAndAck(t *testing.T) {
	var got []string
	fail := ""
	h := &pay.WebhookHandler{
		Resolve: func(*http.Request) (pay.Provider, error) { return &batchFake{fake{name: "adyen"}}, nil },
		OnEvent: func(_ context.Context, e *pay.Event) error {
			got = append(got, e.ID)
			if e.ID == fail {
				return errors.New("db down")
			}
			return nil
		},
	}
	do := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/w", strings.NewReader(body)))
		return rec
	}

	rec := do("two")
	if rec.Code != 200 || rec.Body.String() != "[accepted]" || strings.Join(got, ",") != "a,b" {
		t.Fatalf("batch: %d %q %v", rec.Code, rec.Body.String(), got)
	}
	// un événement ignoré doit AUSSI recevoir l'ack, sinon le provider rejoue
	if rec = do("none"); rec.Code != 200 || rec.Body.String() != "[accepted]" {
		t.Fatalf("ignored must be acked: %d %q", rec.Code, rec.Body.String())
	}
	if rec = do("bad-sig"); rec.Code != 401 || rec.Body.String() == "[accepted]" {
		t.Fatalf("bad signature must not be acked: %d %q", rec.Code, rec.Body.String())
	}
	// échec sur le 2e événement : 500, pas d'ack (le provider rejouera, l'idempotence fera le tri)
	got, fail = nil, "b"
	if rec = do("two"); rec.Code != 500 || strings.Contains(rec.Body.String(), "[accepted]") {
		t.Fatalf("handler failure: %d %q", rec.Code, rec.Body.String())
	}
}
