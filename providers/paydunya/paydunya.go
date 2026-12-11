// Package paydunya est l'adapter PayDunya ("Paiement Avec Redirection", PAR)
// pour le package pay. PayDunya n'a pas de SDK Go officiel : HTTP direct, stdlib only.
// Doc : https://developers.paydunya.com/doc/EN/http_json
//
// Particularités PayDunya, gérées ici :
//   - pas de champ "référence" : on la glisse dans custom_data (clé pay_reference) ;
//   - l'IPN (callback) est un POST application/x-www-form-urlencoded sans id d'événement
//     et sans vraie signature (juste le SHA-512 de ta clé maître, valeur statique) :
//     par défaut chaque IPN est donc RE-VÉRIFIÉ via l'endpoint confirm avant d'être cru ;
//   - pas d'API de remboursement ni de recherche par référence dans la doc :
//     ce client n'implémente donc ni pay.Refunder ni pay.ReferenceFinder ;
//   - redistribution (PER) : transferts vers d'autres comptes PayDunya via
//     direct-pay/credit-account, gratuits et immédiats (pay.Payouter). PayDunya
//     ne sait PAS répartir dans le paiement lui-même : on encaisse, puis on reverse.
package paydunya

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/noobmaisfier/pay"
)

const (
	Name           = "paydunya"
	DefaultBaseURL = "https://app.paydunya.com"
	customRefKey   = "pay_reference"
)

// Config configure un client PayDunya (une application = un jeu de clés).
type Config struct {
	MasterKey  string // PAYDUNYA-MASTER-KEY. Obligatoire.
	PrivateKey string // PAYDUNYA-PRIVATE-KEY. Obligatoire.
	Token      string // PAYDUNYA-TOKEN. Obligatoire.
	// StoreName : nom affiché sur la page de paiement (store.name, obligatoire côté PayDunya).
	StoreName string
	// Sandbox utilise /sandbox-api (clés de test). Faux = production.
	Sandbox bool
	// CallbackURL : URL de ton endpoint IPN (ex. https://api.shop/webhooks/paydunya).
	// Envoyée dans actions.callback_url de chaque facture. Optionnel si configurée côté PayDunya.
	CallbackURL string
	// SkipIPNConfirm désactive la re-vérification de chaque IPN via l'API confirm.
	// À ne faire que si tu sais pourquoi : le hash d'IPN est statique, donc rejouable
	// s'il fuite.
	SkipIPNConfirm bool

	BaseURL    string // défaut https://app.paydunya.com (tests)
	HTTPClient *http.Client
	// ConfirmTimeout borne l'appel confirm fait pendant ParseWebhook (défaut 4 s).
	ConfirmTimeout time.Duration
}

// Client implémente pay.Provider et pay.Payouter (API PER).
type Client struct {
	cfg Config
	hc  *http.Client
}

var (
	_ pay.Provider = (*Client)(nil)
	_ pay.Payouter = (*Client)(nil)
)

func New(cfg Config) (*Client, error) {
	switch {
	case cfg.MasterKey == "" || cfg.PrivateKey == "" || cfg.Token == "":
		return nil, errors.New("paydunya: MasterKey, PrivateKey and Token are required")
	case cfg.StoreName == "":
		return nil, errors.New("paydunya: StoreName is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.ConfirmTimeout <= 0 {
		cfg.ConfirmTimeout = 4 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{cfg: cfg, hc: hc}, nil
}

func (c *Client) Name() string { return Name }

func (c *Client) apiPrefix() string {
	if c.cfg.Sandbox {
		return "/sandbox-api/v1"
	}
	return "/api/v1"
}

// ---- API objects -----------------------------------------------------------

// amount accepte 5000, "5000" ou "5000.00" (PayDunya mélange nombres et chaînes).
type amount int64

func (a *amount) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*a = 0
		return nil
	}
	m, err := pay.ParseDecimal(s, "XOF")
	if err != nil {
		return err
	}
	*a = amount(m.Amount)
	return nil
}

type invoiceResponse struct {
	ResponseCode  string `json:"response_code"`
	ResponseText  string `json:"response_text"`
	Description   string `json:"description"`
	Token         string `json:"token"`          // réponse de create
	TransactionID string `json:"transaction_id"` // réponse de credit-account
	Invoice       struct {
		Token       string `json:"token"`
		TotalAmount amount `json:"total_amount"`
	} `json:"invoice"`
	CustomData map[string]any `json:"custom_data"`
	Status     string         `json:"status"`
	FailReason string         `json:"fail_reason"`
	Errors     *struct {
		Message     string `json:"message"`
		Description string `json:"description"`
	} `json:"errors"`
}

func (r invoiceResponse) reference() string {
	if v, ok := r.CustomData[customRefKey].(string); ok {
		return v
	}
	return ""
}

func (r invoiceResponse) failure() string {
	switch {
	case r.FailReason != "":
		return r.FailReason
	case r.Errors != nil && r.Errors.Message != "":
		return r.Errors.Message
	}
	return ""
}

// mapStatus : completed → succeeded ; cancelled → expired (PayDunya annule
// automatiquement les factures impayées après 24 h) ; pending et failed restent
// pending : un échec est une tentative, la facture reste payable.
func mapStatus(s string) pay.Status {
	switch strings.ToLower(s) {
	case "completed":
		return pay.StatusSucceeded
	case "cancelled", "canceled":
		return pay.StatusExpired
	default:
		return pay.StatusPending
	}
}

func (r invoiceResponse) toPayment(token string) pay.Payment {
	if r.Invoice.Token != "" {
		token = r.Invoice.Token
	}
	p := pay.Payment{
		Provider:  Name,
		ID:        token,
		Reference: r.reference(),
		Status:    mapStatus(r.Status),
	}
	if r.Invoice.TotalAmount > 0 {
		p.Amount = pay.XOF(int64(r.Invoice.TotalAmount))
	}
	if strings.EqualFold(r.Status, "failed") {
		p.FailureCode = "failed"
		p.FailureMessage = r.failure()
	}
	return p
}

// ---- Provider --------------------------------------------------------------

// CreateCheckout crée une facture PayDunya et renvoie l'URL de paiement.
// Seul XOF (FCFA) est supporté. Metadata est stockée dans custom_data (renvoyée
// par confirm, jamais affichée au client). RestrictToPhone et IdempotencyKey
// sont ignorés : PayDunya ne les supporte pas.
func (c *Client) CreateCheckout(ctx context.Context, req pay.CheckoutRequest) (*pay.Checkout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.Amount.Currency != "XOF" {
		return nil, fmt.Errorf("paydunya: unsupported currency %q (only XOF)", req.Amount.Currency)
	}
	if len(req.Splits) > 0 {
		return nil, fmt.Errorf("%w: paydunya cannot split at charge time; collect then use Payout (PER, package marketplace)", pay.ErrUnsupported)
	}

	custom := make(map[string]any, len(req.Metadata)+1)
	for k, v := range req.Metadata {
		custom[k] = v
	}
	custom[customRefKey] = req.Reference

	invoice := map[string]any{
		"total_amount": req.Amount.Amount,
		"description":  req.Description,
	}
	if req.CustomerEmail != "" {
		invoice["customer"] = map[string]string{"email": req.CustomerEmail}
	}
	actions := map[string]string{"return_url": req.SuccessURL, "cancel_url": req.CancelURL}
	if c.cfg.CallbackURL != "" {
		actions["callback_url"] = c.cfg.CallbackURL
	}

	var resp invoiceResponse
	err := c.do(ctx, http.MethodPost, "/checkout-invoice/create", map[string]any{
		"invoice":     invoice,
		"store":       map[string]string{"name": c.cfg.StoreName},
		"custom_data": custom,
		"actions":     actions,
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Token == "" || resp.ResponseText == "" {
		return nil, &pay.Error{Provider: Name, Code: resp.ResponseCode, Message: "invoice created without token or url"}
	}
	// pas d'expiration explicite dans la réponse : PayDunya annule après 24 h
	return &pay.Checkout{Provider: Name, ID: resp.Token, URL: resp.ResponseText}, nil
}

// GetPayment relit une facture par son token (endpoint confirm). C'est aussi
// l'outil de réconciliation : PayDunya ne documente ni retries d'IPN ni IPN d'expiration.
func (c *Client) GetPayment(ctx context.Context, id string) (*pay.Payment, error) {
	if id == "" {
		return nil, errors.New("paydunya: payment id is required")
	}
	resp, err := c.confirm(ctx, id)
	if err != nil {
		return nil, err
	}
	p := resp.toPayment(id)
	return &p, nil
}

func (c *Client) confirm(ctx context.Context, token string) (*invoiceResponse, error) {
	var resp invoiceResponse
	if err := c.do(ctx, http.MethodGet, "/checkout-invoice/confirm/"+url.PathEscape(token), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---- HTTP ------------------------------------------------------------------

func (c *Client) do(ctx context.Context, method, path string, in any, out *invoiceResponse) error {
	var body io.Reader = http.NoBody
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("paydunya: encode request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+c.apiPrefix()+path, body)
	if err != nil {
		return fmt.Errorf("paydunya: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("PAYDUNYA-MASTER-KEY", c.cfg.MasterKey)
	req.Header.Set("PAYDUNYA-PRIVATE-KEY", c.cfg.PrivateKey)
	req.Header.Set("PAYDUNYA-TOKEN", c.cfg.Token)

	resp, err := c.hc.Do(req)
	if err != nil {
		return &pay.Error{Provider: Name, Message: "request failed", Retryable: true, Err: err}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	// PayDunya répond avec un JSON contenant toujours response_code/response_text ;
	// le succès est response_code == "00", quel que soit le statut HTTP.
	var parsed invoiceResponse
	jsonErr := json.Unmarshal(data, &parsed)

	if resp.StatusCode/100 != 2 || (jsonErr == nil && parsed.ResponseCode != "00") {
		pe := &pay.Error{
			Provider:   Name,
			Code:       parsed.ResponseCode,
			Message:    parsed.ResponseText,
			HTTPStatus: resp.StatusCode,
			Retryable:  resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
		}
		if resp.StatusCode == http.StatusNotFound || looksNotFound(parsed.ResponseText) {
			pe.Err = pay.ErrNotFound
		}
		return pe
	}
	if jsonErr != nil {
		return fmt.Errorf("paydunya: decode response: %w", jsonErr)
	}
	*out = parsed
	return nil
}

func looksNotFound(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "not found") || strings.Contains(s, "introuvable")
}

// ---- IPN (webhook) ---------------------------------------------------------

func (c *Client) masterHash() string {
	sum := sha512.Sum512([]byte(c.cfg.MasterKey))
	return hex.EncodeToString(sum[:])
}

// ParseWebhook traite un IPN PayDunya (POST application/x-www-form-urlencoded,
// clés data[...]). Étapes : 1) vérifie data[hash] = SHA-512(MasterKey) ;
// 2) sauf SkipIPNConfirm, relit la facture via confirm et ne croit QUE cette
// réponse (un IPN forgé avec un hash fuité ne passe pas) ; 3) normalise.
//
// L'IPN n'a pas d'identifiant : Event.ID = "<token>:<statut>", ce qui déduplique
// les rejeux d'un même statut. Si confirm est injoignable, renvoie pay.ErrTemporary.
// Statuts : completed → payment.succeeded ; cancelled → payment.expired ;
// failed → payment.failed (tentative, reste pending) ; pending → ignoré.
func (c *Client) ParseWebhook(body []byte, _ http.Header) (*pay.Event, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("paydunya: decode IPN: %w", err)
	}
	got := strings.ToLower(form.Get("data[hash]"))
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(c.masterHash())) != 1 {
		return nil, pay.ErrInvalidSignature
	}
	token := form.Get("data[invoice][token]")
	if token == "" {
		return nil, errors.New("paydunya: IPN without invoice token")
	}

	var r invoiceResponse
	if c.cfg.SkipIPNConfirm {
		r.Status = form.Get("data[status]")
		r.FailReason = form.Get("data[fail_reason]")
		r.Invoice.Token = token
		if a := form.Get("data[invoice][total_amount]"); a != "" {
			if m, err := pay.ParseDecimal(a, "XOF"); err == nil {
				r.Invoice.TotalAmount = amount(m.Amount)
			}
		}
		r.CustomData = map[string]any{customRefKey: form.Get("data[custom_data][" + customRefKey + "]")}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), c.cfg.ConfirmTimeout)
		defer cancel()
		confirmed, err := c.confirm(ctx, token)
		if err != nil {
			var pe *pay.Error
			if errors.As(err, &pe) && !pe.Retryable && !errors.Is(err, pay.ErrNotFound) {
				return nil, err
			}
			if errors.Is(err, pay.ErrNotFound) {
				return nil, fmt.Errorf("paydunya: IPN for unknown invoice %q: %w", token, err)
			}
			return nil, fmt.Errorf("%w: confirm %s: %v", pay.ErrTemporary, token, err)
		}
		r = *confirmed
	}

	var et pay.EventType
	switch strings.ToLower(r.Status) {
	case "completed":
		et = pay.EventPaymentSucceeded
	case "cancelled", "canceled":
		et = pay.EventPaymentExpired
	case "failed":
		et = pay.EventPaymentFailed
	default:
		return nil, pay.ErrIgnoredEvent
	}
	p := r.toPayment(token)
	return &pay.Event{
		ID:       token + ":" + strings.ToLower(r.Status),
		Provider: Name,
		Type:     et,
		Payment:  p,
		Raw:      append([]byte(nil), body...),
	}, nil
}

// ---- Redistribution (PER) --------------------------------------------------

// Payout transfère Amount (XOF) vers un autre compte PayDunya
// (Recipient.Account = email ou numéro du compte PayDunya du bénéficiaire).
// Prérequis : activer « Paiement Et Redistribution » dans la configuration de
// ton application PayDunya. Le transfert est gratuit et immédiat.
//
// ATTENTION, pas d'idempotence : la doc ne documente aucune clé d'idempotence.
// Réserve la Reference dans ta base (clé unique) AVANT l'appel et ne rejoue
// JAMAIS un reversement dont l'issue est inconnue : sur timeout ou erreur 5xx,
// l'erreur renvoyée est non retryable et enveloppe pay.ErrAmbiguous. Vérifie
// alors le tableau de bord PayDunya avant toute nouvelle tentative.
func (c *Client) Payout(ctx context.Context, req pay.PayoutRequest) (*pay.Payout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.Amount.Currency != "XOF" {
		return nil, fmt.Errorf("paydunya: unsupported currency %q (only XOF)", req.Amount.Currency)
	}
	var resp invoiceResponse
	err := c.do(ctx, http.MethodPost, "/direct-pay/credit-account", map[string]any{
		"account_alias": req.Recipient.Account,
		"amount":        req.Amount.Amount,
	}, &resp)
	if err != nil {
		var pe *pay.Error
		if errors.As(err, &pe) && pe.Retryable {
			pe.Retryable = false // ne jamais rejouer automatiquement un transfert d'argent
			pe.Err = errors.Join(pay.ErrAmbiguous, pe.Err)
		}
		return nil, err
	}
	return &pay.Payout{
		Provider:  Name,
		ID:        resp.TransactionID,
		Reference: req.Reference,
		Amount:    req.Amount,
		Status:    pay.PayoutSucceeded, // response_code 00 : transfert immédiat
	}, nil
}

// GetPayout n'est pas supporté : PayDunya ne documente pas de lecture d'un transfert PER.
func (c *Client) GetPayout(context.Context, string) (*pay.Payout, error) {
	return nil, fmt.Errorf("%w: paydunya has no documented payout lookup", pay.ErrUnsupported)
}
