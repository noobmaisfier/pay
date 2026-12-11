// Package wave est l'adapter Wave (Checkout API) pour le package pay.
// Wave n'a pas de SDK Go officiel : on parle directement à l'API REST
// (https://docs.wave.com/checkout), en stdlib uniquement.
package wave

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/noobmaisfier/pay"
)

const (
	Name             = "wave"
	DefaultBaseURL   = "https://api.wave.com"
	defaultTolerance = 5 * time.Minute
)

// Config configure un client Wave (un client = un wallet Wave Business).
type Config struct {
	// APIKey : clé "wave_sn_prod_..." du Business Portal. Obligatoire.
	APIKey string
	// SigningSecret : secret "wave_sn_AKS_..." si la clé a le request signing
	// activé (recommandé : une clé fuitée ne suffit plus à appeler l'API).
	SigningSecret string
	// WebhookSecret : secret du webhook ("wave_sn_WHS_..." en mode signing
	// secret, ou le shared secret). Le mode est détecté d'après les en-têtes
	// reçus : Wave-Signature (HMAC) ou Authorization: Bearer (shared secret).
	WebhookSecret string

	BaseURL    string           // défaut https://api.wave.com
	HTTPClient *http.Client     // défaut : timeout 15 s
	Now        func() time.Time // injectable pour les tests
	// WebhookTolerance : écart d'horloge max accepté sur Wave-Signature (défaut 5 min).
	WebhookTolerance time.Duration
}

// Client implémente pay.Provider, pay.Refunder, pay.Expirer, pay.ReferenceFinder et pay.Payouter.
type Client struct {
	cfg Config
	hc  *http.Client
}

var (
	_ pay.Provider        = (*Client)(nil)
	_ pay.Refunder        = (*Client)(nil)
	_ pay.Expirer         = (*Client)(nil)
	_ pay.ReferenceFinder = (*Client)(nil)
	_ pay.Payouter        = (*Client)(nil)
	_ pay.PayoutFinder    = (*Client)(nil)
)

// New valide la config et construit le client.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("wave: APIKey is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.WebhookTolerance <= 0 {
		cfg.WebhookTolerance = defaultTolerance
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{cfg: cfg, hc: hc}, nil
}

func (c *Client) Name() string { return Name }

// ---- API objects -----------------------------------------------------------

type session struct {
	ID               string  `json:"id"`
	Amount           string  `json:"amount"`
	CheckoutStatus   string  `json:"checkout_status"`
	ClientReference  *string `json:"client_reference"`
	Currency         string  `json:"currency"`
	LastPaymentError *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"last_payment_error"`
	PaymentStatus string `json:"payment_status"`
	TransactionID string `json:"transaction_id"`
	WaveLaunchURL string `json:"wave_launch_url"`
	WhenCompleted string `json:"when_completed"`
	WhenCreated   string `json:"when_created"`
	WhenExpires   string `json:"when_expires"`
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// mapStatus traduit les statuts Wave. Le statut reflète l'état du CHECKOUT,
// pas de la dernière tentative : un paiement échoué reste pending (le client
// peut réessayer) jusqu'à succès ou expiration.
func mapStatus(checkoutStatus, paymentStatus string) pay.Status {
	switch {
	case paymentStatus == "succeeded":
		return pay.StatusSucceeded
	case checkoutStatus == "expired":
		return pay.StatusExpired
	case paymentStatus == "cancelled":
		return pay.StatusFailed
	default:
		return pay.StatusPending
	}
}

func (s session) toPayment() (pay.Payment, error) {
	p := pay.Payment{
		Provider:      Name,
		ID:            s.ID,
		Status:        mapStatus(s.CheckoutStatus, s.PaymentStatus),
		TransactionID: s.TransactionID,
		CreatedAt:     parseTime(s.WhenCreated),
	}
	if s.ClientReference != nil {
		p.Reference = *s.ClientReference
	}
	if s.Amount != "" && s.Currency != "" {
		m, err := pay.ParseDecimal(s.Amount, s.Currency)
		if err != nil {
			return p, err
		}
		p.Amount = m
	}
	if p.Status == pay.StatusSucceeded {
		p.PaidAt = parseTime(s.WhenCompleted)
	}
	if s.LastPaymentError != nil {
		p.FailureCode = s.LastPaymentError.Code
		p.FailureMessage = s.LastPaymentError.Message
	}
	return p, nil
}

// ---- Provider --------------------------------------------------------------

type createBody struct {
	Amount              string `json:"amount"`
	Currency            string `json:"currency"`
	ClientReference     string `json:"client_reference,omitempty"`
	RestrictPayerMobile string `json:"restrict_payer_mobile,omitempty"`
	SuccessURL          string `json:"success_url"`
	ErrorURL            string `json:"error_url"`
}

// CreateCheckout crée une session Wave. Redirige le client vers Checkout.URL
// dans son navigateur (jamais dans une webview : le retour vers l'app Wave
// échouerait). Metadata et IdempotencyKey sont ignorés (non supportés par Wave).
func (c *Client) CreateCheckout(ctx context.Context, req pay.CheckoutRequest) (*pay.Checkout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if len(req.Splits) > 0 {
		return nil, fmt.Errorf("%w: wave cannot split at charge time; collect then use Payout (package marketplace)", pay.ErrUnsupported)
	}
	for _, u := range []string{req.SuccessURL, req.CancelURL} {
		if !strings.HasPrefix(u, "https://") {
			return nil, fmt.Errorf("wave: success and cancel URLs must use https (got %q)", u)
		}
	}
	var s session
	err := c.do(ctx, http.MethodPost, "/v1/checkout/sessions", createBody{
		Amount:              req.Amount.Decimal(),
		Currency:            req.Amount.Currency,
		ClientReference:     req.Reference,
		RestrictPayerMobile: req.RestrictToPhone,
		SuccessURL:          req.SuccessURL,
		ErrorURL:            req.CancelURL,
	}, &s)
	if err != nil {
		return nil, err
	}
	return &pay.Checkout{
		Provider:  Name,
		ID:        s.ID,
		URL:       s.WaveLaunchURL,
		ExpiresAt: parseTime(s.WhenExpires),
	}, nil
}

// GetPayment relit un checkout par son id ("cos-..."). C'est l'outil de
// réconciliation : Wave peut perdre, doubler ou désordonner des webhooks, et
// n'en envoie aucun à l'expiration d'un checkout.
func (c *Client) GetPayment(ctx context.Context, id string) (*pay.Payment, error) {
	if id == "" {
		return nil, errors.New("wave: payment id is required")
	}
	var s session
	if err := c.do(ctx, http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(id), nil, &s); err != nil {
		return nil, err
	}
	p, err := s.toPayment()
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// FindByReference retrouve les checkouts créés avec cette Reference.
func (c *Client) FindByReference(ctx context.Context, reference string) ([]pay.Payment, error) {
	var out struct {
		Result []session `json:"result"`
	}
	q := url.Values{"client_reference": {reference}}
	if err := c.do(ctx, http.MethodGet, "/v1/checkout/sessions/search?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	ps := make([]pay.Payment, 0, len(out.Result))
	for _, s := range out.Result {
		p, err := s.toPayment()
		if err != nil {
			return nil, err
		}
		ps = append(ps, p)
	}
	return ps, nil
}

// Refund rembourse intégralement un paiement. Wave ne supporte pas les
// remboursements partiels : amount doit être nil, sinon pay.ErrUnsupported.
// Rejouer l'appel est sans effet (Wave renvoie 200 sans créer de transaction).
func (c *Client) Refund(ctx context.Context, paymentID string, amount *pay.Money) error {
	if amount != nil {
		return fmt.Errorf("%w: wave refunds the full amount only", pay.ErrUnsupported)
	}
	return c.do(ctx, http.MethodPost, "/v1/checkout/sessions/"+url.PathEscape(paymentID)+"/refund", nil, nil)
}

// Expire clôture un checkout ouvert (409 si déjà complété ou expiré).
func (c *Client) Expire(ctx context.Context, paymentID string) error {
	return c.do(ctx, http.MethodPost, "/v1/checkout/sessions/"+url.PathEscape(paymentID)+"/expire", nil, nil)
}

// ---- HTTP ------------------------------------------------------------------

func sign(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	return c.doH(ctx, method, path, nil, in, out)
}

func (c *Client) doH(ctx context.Context, method, path string, extra map[string]string, in, out any) error {
	var raw []byte
	if in != nil {
		var err error
		if raw, err = json.Marshal(in); err != nil {
			return fmt.Errorf("wave: encode request: %w", err)
		}
	}
	var body io.Reader = http.NoBody
	if raw != nil {
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("wave: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cfg.SigningSecret != "" {
		// corps vide (GET, refund, expire) → payload = timestamp seul
		ts := c.cfg.Now().Unix()
		req.Header.Set("Wave-Signature", fmt.Sprintf("t=%d,v1=%s", ts, sign(c.cfg.SigningSecret, ts, raw)))
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return &pay.Error{Provider: Name, Message: "request failed", Retryable: true, Err: err}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode/100 != 2 {
		return apiError(resp.StatusCode, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("wave: decode response: %w", err)
		}
	}
	return nil
}

func apiError(status int, data []byte) error {
	var e struct {
		Code         string          `json:"code"`
		Message      string          `json:"message"`
		ErrorCode    string          `json:"error_code"`
		ErrorMessage string          `json:"error_message"`
		Error        json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(data, &e)
	pe := &pay.Error{
		Provider:   Name,
		Code:       firstNonEmpty(e.ErrorCode, e.Code),
		Message:    firstNonEmpty(e.ErrorMessage, e.Message),
		HTTPStatus: status,
		Retryable:  status == http.StatusTooManyRequests || status >= 500,
	}
	var nested struct{ Code, Message string }
	if len(e.Error) > 0 && json.Unmarshal(e.Error, &nested) == nil {
		pe.Code = firstNonEmpty(pe.Code, nested.Code)
		pe.Message = firstNonEmpty(pe.Message, nested.Message)
	}
	if status == http.StatusNotFound {
		pe.Err = pay.ErrNotFound
	}
	return pe
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---- Webhooks --------------------------------------------------------------

// ParseWebhook vérifie puis normalise un webhook Wave. Passe le corps BRUT :
// re-sérialiser le JSON change les octets et invalide la signature.
//
// Événements gérés : checkout.session.completed → payment.succeeded,
// checkout.session.payment_failed → payment.failed (tentative, statut pending).
// Wave envoie aussi les événements du wallet entier (merchant.payment_received,
// b2b.*...) : ils renvoient pay.ErrIgnoredEvent.
func (c *Client) ParseWebhook(body []byte, h http.Header) (*pay.Event, error) {
	if err := c.verify(body, h); err != nil {
		return nil, err
	}
	var env struct {
		ID   string          `json:"id"`
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("wave: decode webhook: %w", err)
	}
	if env.ID == "" {
		return nil, errors.New("wave: webhook without event id")
	}
	var et pay.EventType
	switch env.Type {
	case "checkout.session.completed":
		et = pay.EventPaymentSucceeded
	case "checkout.session.payment_failed":
		et = pay.EventPaymentFailed
	default:
		return nil, pay.ErrIgnoredEvent
	}
	var s session
	if err := json.Unmarshal(env.Data, &s); err != nil {
		return nil, fmt.Errorf("wave: decode webhook data: %w", err)
	}
	p, err := s.toPayment()
	if err != nil {
		return nil, err
	}
	if et == pay.EventPaymentSucceeded {
		p.Status = pay.StatusSucceeded
		if p.PaidAt.IsZero() {
			p.PaidAt = parseTime(s.WhenCompleted)
		}
	} else {
		p.Status = pay.StatusPending // tentative échouée : le checkout reste ouvert
	}
	return &pay.Event{ID: env.ID, Provider: Name, Type: et, Payment: p, Raw: append([]byte(nil), body...)}, nil
}

func (c *Client) verify(body []byte, h http.Header) error {
	secret := c.cfg.WebhookSecret
	if secret == "" {
		return errors.New("wave: WebhookSecret is not configured")
	}
	if sig := h.Get("Wave-Signature"); sig != "" {
		return c.verifySignature(secret, sig, body)
	}
	if auth := h.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		got := []byte(strings.TrimPrefix(auth, "Bearer "))
		if subtle.ConstantTimeCompare(got, []byte(secret)) == 1 {
			return nil
		}
	}
	return pay.ErrInvalidSignature
}

func (c *Client) verifySignature(secret, header string, body []byte) error {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1": // plusieurs v1 pendant une rotation de secret
			sigs = append(sigs, v)
		}
	}
	if ts == "" || len(sigs) == 0 {
		return fmt.Errorf("%w: malformed Wave-Signature", pay.ErrInvalidSignature)
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: bad timestamp", pay.ErrInvalidSignature)
	}
	skew := c.cfg.Now().Sub(time.Unix(t, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > c.cfg.WebhookTolerance {
		return fmt.Errorf("%w: timestamp outside tolerance", pay.ErrInvalidSignature)
	}
	want := []byte(sign(secret, t, body))
	for _, s := range sigs {
		if hmac.Equal([]byte(s), want) {
			return nil
		}
	}
	return pay.ErrInvalidSignature
}

// ---- Payouts ---------------------------------------------------------------

type payoutObject struct {
	ID              string `json:"id"`
	Currency        string `json:"currency"`
	ReceiveAmount   string `json:"receive_amount"`
	Fee             string `json:"fee"`
	Mobile          string `json:"mobile"`
	Name            string `json:"name"`
	ClientReference string `json:"client_reference"`
	Status          string `json:"status"`
	Timestamp       string `json:"timestamp"`
	PayoutError     *struct {
		ErrorCode    string `json:"error_code"`
		ErrorMessage string `json:"error_message"`
		Code         string `json:"code"`
		Message      string `json:"message"`
	} `json:"payout_error"`
}

// mapPayoutStatus : la doc Wave liste processing, failed et succeeded. "reversed"
// n'y est pas documenté (l'endpoint /reverse existe) : on le traduit par prudence.
func mapPayoutStatus(s string) pay.PayoutStatus {
	switch s {
	case "succeeded":
		return pay.PayoutSucceeded
	case "failed":
		return pay.PayoutFailed
	case "reversed":
		return pay.PayoutReversed
	default:
		return pay.PayoutPending
	}
}

func (o payoutObject) toPayout() (*pay.Payout, error) {
	p := &pay.Payout{
		Provider:  Name,
		ID:        o.ID,
		Reference: o.ClientReference,
		Status:    mapPayoutStatus(o.Status),
		CreatedAt: parseTime(o.Timestamp),
	}
	var err error
	if o.ReceiveAmount != "" {
		if p.Amount, err = pay.ParseDecimal(o.ReceiveAmount, o.Currency); err != nil {
			return nil, err
		}
	}
	if o.Fee != "" {
		if p.Fee, err = pay.ParseDecimal(o.Fee, o.Currency); err != nil {
			return nil, err
		}
	}
	if o.PayoutError != nil {
		p.FailureCode = firstNonEmpty(o.PayoutError.ErrorCode, o.PayoutError.Code)
		p.FailureMessage = firstNonEmpty(o.PayoutError.ErrorMessage, o.PayoutError.Message)
	}
	return p, nil
}

// idempotencyKey dérive une clé d'idempotence au format UUID à partir de la
// Reference : même Reference → même clé → jamais deux versements.
func idempotencyKey(reference string) string {
	sum := sha256.Sum256([]byte("pay/wave/payout/" + reference))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50 // version 5-like
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Payout envoie de l'argent à un numéro Wave (API Payout, synchrone). Le
// bénéficiaire reçoit exactement Amount ; Wave prélève ses frais EN PLUS sur
// ton solde (Payout.Fee). Recipient.Account = numéro E.164 (+221...), dans le
// même pays que ton wallet Business.
//
// Wave n'envoie AUCUN webhook pour les reversements (sa liste d'événements ne
// contient que checkout, B2B/merchant reçus et remittance) : un reversement
// "processing" se suit par relecture (GetPayout, FindPayoutByReference, ou
// marketplace.WaitForPayout / ReconcilePayouts).
//
// Rejouer le même PayoutRequest (même Reference) est sûr : la clé d'idempotence
// est dérivée de la Reference, donc un retry après timeout ne paie pas deux fois.
func (c *Client) Payout(ctx context.Context, req pay.PayoutRequest) (*pay.Payout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(req.Recipient.Account, "+") {
		return nil, errors.New("wave: Recipient.Account must be an E.164 mobile number (+221...)")
	}
	body := map[string]string{
		"currency":         req.Amount.Currency,
		"receive_amount":   req.Amount.Decimal(),
		"mobile":           req.Recipient.Account,
		"client_reference": req.Reference,
	}
	if req.Recipient.Name != "" {
		body["name"] = req.Recipient.Name
	}
	if d := []rune(req.Description); len(d) > 0 {
		if len(d) > 40 { // limite Wave
			d = d[:40]
		}
		body["payment_reason"] = string(d)
	}
	var o payoutObject
	err := c.doH(ctx, http.MethodPost, "/v1/payout", map[string]string{"Idempotency-Key": idempotencyKey(req.Reference)}, body, &o)
	if err != nil {
		return nil, err
	}
	return o.toPayout()
}

// GetPayout relit un reversement par son id ("pt-...").
func (c *Client) GetPayout(ctx context.Context, id string) (*pay.Payout, error) {
	if id == "" {
		return nil, errors.New("wave: payout id is required")
	}
	var o payoutObject
	if err := c.do(ctx, http.MethodGet, "/v1/payout/"+url.PathEscape(id), nil, &o); err != nil {
		return nil, err
	}
	return o.toPayout()
}

// FindPayoutByReference retrouve les reversements créés avec cette Reference
// (client_reference). Plus d'un résultat = doublon à investiguer.
func (c *Client) FindPayoutByReference(ctx context.Context, reference string) ([]pay.Payout, error) {
	if reference == "" {
		return nil, errors.New("wave: reference is required")
	}
	var out struct {
		Result []payoutObject `json:"result"`
	}
	q := url.Values{"client_reference": {reference}}
	if err := c.do(ctx, http.MethodGet, "/v1/payouts/search?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	pos := make([]pay.Payout, 0, len(out.Result))
	for _, o := range out.Result {
		p, err := o.toPayout()
		if err != nil {
			return nil, err
		}
		pos = append(pos, *p)
	}
	return pos, nil
}
