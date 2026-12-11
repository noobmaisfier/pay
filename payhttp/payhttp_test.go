package payhttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/payhttp"
)

type fakeProvider struct {
	name  string
	pay   *pay.Payment
	err   error
	calls int
}

func (f *fakeProvider) Name() string { return f.name }
func (f *fakeProvider) CreateCheckout(context.Context, pay.CheckoutRequest) (*pay.Checkout, error) {
	return nil, nil
}
func (f *fakeProvider) GetPayment(context.Context, string) (*pay.Payment, error) {
	f.calls++
	return f.pay, f.err
}
func (f *fakeProvider) ParseWebhook([]byte, http.Header) (*pay.Event, error) { return nil, nil }

type fakeCreator struct {
	co   *pay.Checkout
	err  error
	last pay.CheckoutRequest
}

func (f *fakeCreator) CreateCheckout(_ context.Context, r pay.CheckoutRequest) (*pay.Checkout, error) {
	f.last = r
	return f.co, f.err
}

// sameJSON compare deux JSON structurellement ; le contrat est partagé avec le client TypeScript.
func sameJSON(t *testing.T, got []byte, fixture string) {
	t.Helper()
	want, err := os.ReadFile("../contract/" + fixture)
	if err != nil {
		t.Fatal(err)
	}
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, got)
	}
	_ = json.Unmarshal(want, &w)
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("response differs from contract/%s\n got: %s\nwant: %s", fixture, got, want)
	}
}

func post(h http.Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/checkouts", strings.NewReader(body)))
	return rec
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.Handle("GET /payments/{provider}/{id}", h)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

var okReq = pay.CheckoutRequest{Reference: "order-42", Amount: pay.XOF(5000), SuccessURL: "https://x/ok", CancelURL: "https://x/ko"}

func TestCheckout_MatchesContract_AndPriceComesFromServer(t *testing.T) {
	exp, _ := time.Parse(time.RFC3339, "2026-12-09T10:13:04Z")
	c := &fakeCreator{co: &pay.Checkout{Provider: "wave", ID: "cos-18qq25rgr100a", URL: "https://pay.wave.com/c/cos-18qq25rgr100a", ExpiresAt: exp}}
	var seenBody string
	h := payhttp.CheckoutHandler(c, func(_ context.Context, _ *http.Request, body json.RawMessage) (pay.CheckoutRequest, error) {
		seenBody = string(body)
		return okReq, nil // le montant vient d'ici, jamais du corps
	})

	// un client malveillant tente d'imposer son prix : le resolver le voit, mais le montant reste celui du serveur
	rec := post(h, `{"orderId":"42","amount":1,"currency":"XOF"}`)
	if rec.Code != 201 || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	sameJSON(t, rec.Body.Bytes(), "checkout.json")
	if !strings.Contains(seenBody, `"orderId":"42"`) || c.last.Amount != pay.XOF(5000) {
		t.Fatalf("server must decide the amount: body=%s last=%+v", seenBody, c.last)
	}
}

func TestCheckout_Errors(t *testing.T) {
	var resolveErr, createErr error
	c := &fakeCreator{}
	h := payhttp.CheckoutHandler(c, func(context.Context, *http.Request, json.RawMessage) (pay.CheckoutRequest, error) {
		return okReq, resolveErr
	})

	// erreur volontaire de l'app : statut et code repris tels quels
	resolveErr = &payhttp.Error{Status: 409, Code: "order_already_paid", Message: "this order is already paid"}
	if rec := post(h, `{}`); rec.Code != 409 || !strings.Contains(rec.Body.String(), `"order_already_paid"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	resolveErr = nil

	// aucun provider : correspond exactement au contrat d'erreur partagé
	c.err = pay.ErrNoProvider
	rec := post(h, `{}`)
	if rec.Code != 422 {
		t.Fatalf("%d", rec.Code)
	}
	sameJSON(t, rec.Body.Bytes(), "error.json")

	// provider indisponible : 503 retryable ; provider qui refuse : 422 SANS fuite du message interne
	createErr = &pay.Error{Provider: "wave", Code: "x", Message: "secret key sk_live_123 rejected", Retryable: true}
	c.err = createErr
	if rec := post(h, `{}`); rec.Code != 503 || strings.Contains(rec.Body.String(), "sk_live") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	c.err = &pay.Error{Provider: "wave", Code: "x", Message: "secret key sk_live_123 rejected"}
	if rec := post(h, `{}`); rec.Code != 422 || strings.Contains(rec.Body.String(), "sk_live") || !strings.Contains(rec.Body.String(), "provider_error") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// erreur inconnue : 500 générique, rien de interne
	c.err = errors.New("pq: password authentication failed for user admin")
	if rec := post(h, `{}`); rec.Code != 500 || strings.Contains(rec.Body.String(), "pq:") || strings.Contains(rec.Body.String(), "admin") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}

	// entrées invalides
	if rec := post(h, `{not json`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_json") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := post(h, `{"x":"`+strings.Repeat("a", 70<<10)+`"}`); rec.Code != 413 {
		t.Fatalf("oversized body: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/checkouts", nil))
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("method: %d", rec.Code)
	}
}

func TestPayment_MatchesContract(t *testing.T) {
	created, _ := time.Parse(time.RFC3339, "2026-12-08T10:13:04Z")
	paid, _ := time.Parse(time.RFC3339, "2026-12-08T10:15:32Z")
	wave := &fakeProvider{name: "wave", pay: &pay.Payment{
		Provider: "wave", ID: "cos-18qq25rgr100a", Reference: "order-42", Amount: pay.XOF(5000),
		Status: pay.StatusSucceeded, TransactionID: "TCN4Y4ZC3FM", CreatedAt: created, PaidAt: paid,
	}}
	adyen := &fakeProvider{name: "adyen", pay: &pay.Payment{
		Provider: "adyen", ID: "PL3F8A1B2C", Reference: "order-43", Amount: pay.EUR(1000), Status: pay.StatusPending,
	}}
	manual := &fakeProvider{name: "adyen-manual", pay: &pay.Payment{
		Provider: "adyen-manual", ID: "8535", Reference: "order-44", Amount: pay.EUR(5000),
		Status: pay.StatusAuthorized, TransactionID: "8535",
	}}
	r := pay.NewRouter(wave, adyen, manual)
	h := payhttp.PaymentHandler(r, func(context.Context, *http.Request, string, string) error { return nil })

	rec := get(h, "/payments/wave/cos-18qq25rgr100a")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	sameJSON(t, rec.Body.Bytes(), "payment.json")

	// champs vides absents (omitzero) : le client TypeScript les traite comme optionnels
	rec = get(h, "/payments/adyen/PL3F8A1B2C")
	sameJSON(t, rec.Body.Bytes(), "payment_pending.json")

	// capture manuelle : le statut "authorized" fait partie du contrat TypeScript
	rec = get(h, "/payments/adyen-manual/8535")
	sameJSON(t, rec.Body.Bytes(), "payment_authorized.json")
}

func TestPayment_AuthorizeRunsBeforeAnyProviderCall(t *testing.T) {
	wave := &fakeProvider{name: "wave", pay: &pay.Payment{Provider: "wave", ID: "x", Status: pay.StatusPending}}
	r := pay.NewRouter(wave)
	deny := func(context.Context, *http.Request, string, string) error {
		return &payhttp.Error{Status: 403, Code: "forbidden", Message: "not your payment"}
	}
	rec := get(payhttp.PaymentHandler(r, deny), "/payments/wave/someone-elses-payment")
	if rec.Code != 403 || wave.calls != 0 {
		t.Fatalf("denied request must not reach the provider: %d calls=%d", rec.Code, wave.calls)
	}

	allow := func(context.Context, *http.Request, string, string) error { return nil }
	h := payhttp.PaymentHandler(r, allow)
	if rec := get(h, "/payments/nope/x"); rec.Code != 404 {
		t.Fatalf("unknown provider: %d", rec.Code)
	}
	wave.err = pay.ErrNotFound
	if rec := get(h, "/payments/wave/x"); rec.Code != 404 {
		t.Fatalf("unknown payment: %d", rec.Code)
	}
}

func TestConstructors_RefuseUnsafeSetup(t *testing.T) {
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s must panic", name)
			}
		}()
		f()
	}
	r := pay.NewRouter()
	mustPanic("PaymentHandler without Authorize", func() { payhttp.PaymentHandler(r, nil) })
	mustPanic("CheckoutHandler without resolver", func() { payhttp.CheckoutHandler(&fakeCreator{}, nil) })
}
