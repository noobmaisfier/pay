// Package adyen est l'adapter Adyen pour le package pay. Il utilise le SDK Go
// officiel (adyen-go-api-library) ; c'est un module Go séparé pour ne pas
// imposer ce SDK volumineux aux apps qui n'utilisent pas Adyen.
//
// Flux : Pay by Link (POST /paymentLinks) → le client est redirigé vers une
// page de paiement hébergée par Adyen, comme pour Wave/PayDunya/Stripe Checkout.
//
// Particularités Adyen, gérées ici :
//   - le webhook DOIT recevoir la réponse "[accepted]" (WebhookResponder), même
//     pour les événements ignorés, sinon Adyen rejoue puis désactive le webhook ;
//   - une requête webhook peut contenir plusieurs événements (BatchParser) ;
//   - authenticité = HMAC-SHA256 (clé hex) dans additionalData.hmacSignature ;
//   - Payment.ID des événements = PSP reference (pas l'id du lien) : c'est elle
//     qu'il faut pour rembourser. Corrèle toujours via Payment.Reference
//     (= merchantReference = ta Reference).
package adyen

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	adyensdk "github.com/adyen/adyen-go-api-library/v21/src/adyen"
	"github.com/adyen/adyen-go-api-library/v21/src/checkout"
	"github.com/adyen/adyen-go-api-library/v21/src/common"
	"github.com/adyen/adyen-go-api-library/v21/src/hmacvalidator"
	"github.com/adyen/adyen-go-api-library/v21/src/webhook"
	"github.com/noobmaisfier/pay"
)

// Name est le nom par défaut du provider.
const Name = "adyen"

// Config configure un client Adyen (un client = un merchant account).
type Config struct {
	APIKey          string // clé API de l'API credential. Obligatoire.
	MerchantAccount string // nom du merchant account. Obligatoire.

	// Live : production. Exige LiveURLPrefix (Customer Area → Developers →
	// API URLs, ex. "1797a841fbb37ca7-AdyenDemo"). Faux = environnement de test.
	Live          bool
	LiveURLPrefix string

	// HMACKey : clé HMAC du webhook, en hexadécimal (Customer Area → Webhooks →
	// Security). Obligatoire pour ParseWebhook.
	HMACKey string
	// WebhookUsername/Password : Basic auth optionnel du webhook (en plus du HMAC).
	WebhookUsername string
	WebhookPassword string

	// LinkTTL : durée de validité des liens (défaut Adyen : 24 h, max 70 jours).
	LinkTTL time.Duration

	// ManualCapture : les liens créés par CE client sont en capture manuelle
	// (manualCapture=true). Le client paie, les fonds sont seulement RÉSERVÉS :
	// AUTHORISATION donne payment.authorized, et c'est Capture (puis le webhook
	// CAPTURE, à activer dans Customer Area → Webhooks) qui donne payment.succeeded.
	// Pour mélanger capture automatique et manuelle, crée deux clients avec des
	// Name différents ("adyen" et "adyen-manual") et un endpoint webhook chacun.
	ManualCapture bool
	// Name remplace le nom du provider (défaut "adyen"), utile avec deux clients.
	Name string

	HTTPClient *http.Client // défaut : timeout 15 s
	// CheckoutEndpoint remplace l'URL de base Checkout (tests). Inclut la version : https://host/checkout/v71.
	CheckoutEndpoint string
}

// Client implémente pay.Provider, pay.Refunder, pay.Expirer, pay.BatchParser,
// pay.WebhookResponder, pay.NativeSplitter (splits Adyen for Platforms),
// pay.Capturer et pay.Voider (capture manuelle).
type Client struct {
	cfg Config
	api *checkout.APIClient
	now func() time.Time
}

var (
	_ pay.Provider         = (*Client)(nil)
	_ pay.Refunder         = (*Client)(nil)
	_ pay.Expirer          = (*Client)(nil)
	_ pay.BatchParser      = (*Client)(nil)
	_ pay.WebhookResponder = (*Client)(nil)
	_ pay.NativeSplitter   = (*Client)(nil)
	_ pay.Capturer         = (*Client)(nil)
	_ pay.Voider           = (*Client)(nil)
)

func New(cfg Config) (*Client, error) {
	switch {
	case cfg.APIKey == "" || cfg.MerchantAccount == "":
		return nil, errors.New("adyen: APIKey and MerchantAccount are required")
	case cfg.Live && cfg.LiveURLPrefix == "":
		return nil, errors.New("adyen: LiveURLPrefix is required in live mode")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		// toujours fournir notre client : sinon le SDK modifie http.DefaultClient (global)
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	env := common.TestEnv
	if cfg.Live {
		env = common.LiveEnv
	}
	sdkCfg := &common.Config{
		ApiKey:                cfg.APIKey,
		Environment:           env,
		LiveEndpointURLPrefix: cfg.LiveURLPrefix,
		HTTPClient:            hc,
		ApplicationName:       "noobmaisfier/pay",
	}
	client := adyensdk.NewClient(sdkCfg)
	if cfg.CheckoutEndpoint != "" {
		sdkCfg.CheckoutEndpoint = cfg.CheckoutEndpoint
	}
	return &Client{cfg: cfg, api: client.Checkout(), now: time.Now}, nil
}

func (c *Client) Name() string {
	if c.cfg.Name != "" {
		return c.cfg.Name
	}
	return Name
}

// key borne une clé d'idempotence à 64 caractères (limite Adyen) sans perdre l'unicité.
func key(s string) string {
	if len(s) <= 64 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---- Provider --------------------------------------------------------------

// CreateCheckout crée un lien de paiement Adyen. CancelURL est ignoré (Pay by
// Link n'a qu'un returnUrl, appelé quel que soit le résultat : lis le statut
// côté serveur) ; RestrictToPhone aussi.
func (c *Client) CreateCheckout(ctx context.Context, req pay.CheckoutRequest) (*pay.Checkout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	r := checkout.PaymentLinkRequest{
		Amount:          checkout.Amount{Currency: req.Amount.Currency, Value: req.Amount.Amount},
		MerchantAccount: c.cfg.MerchantAccount,
		Reference:       req.Reference,
		ReturnUrl:       &req.SuccessURL,
	}
	if req.Description != "" {
		r.Description = &req.Description
	}
	if req.CustomerEmail != "" {
		r.ShopperEmail = &req.CustomerEmail
	}
	if len(req.Metadata) > 0 {
		m := make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			m[k] = v
		}
		r.Metadata = &m
	}
	if len(req.Splits) > 0 {
		r.Splits = toAdyenSplits(req.Splits)
	}
	if c.cfg.ManualCapture {
		manual := true
		r.ManualCapture = &manual
	}
	if c.cfg.LinkTTL > 0 {
		exp := c.now().Add(c.cfg.LinkTTL).UTC()
		r.ExpiresAt = &exp
	}

	in := c.api.PaymentLinksApi.PaymentLinksInput().PaymentLinkRequest(r)
	if req.IdempotencyKey != "" {
		in = in.IdempotencyKey(key(req.IdempotencyKey))
	}
	resp, httpRes, err := c.api.PaymentLinksApi.PaymentLinks(ctx, in)
	if err != nil {
		return nil, wrapErr(err, httpRes)
	}
	co := &pay.Checkout{Provider: c.Name(), ID: resp.Id, URL: resp.Url}
	if resp.ExpiresAt != nil {
		co.ExpiresAt = *resp.ExpiresAt
	}
	return co, nil
}

// CanSplit : Adyen répartit dans le paiement entre plusieurs balance accounts
// (Adyen for Platforms). Seller.Account = balance account id ; la part de la
// plateforme devient un split "Commission". Nécessite un compte Adyen for
// Platforms/Balance Platform configuré : valide les types de split et la prise
// en charge des frais (PaymentFee) sur ton compte, je n'ai pas pu le tester.
func (c *Client) CanSplit(splits []pay.Split) bool {
	for _, s := range splits {
		if s.Role == pay.SplitSeller && s.Account != "" {
			return true
		}
	}
	return false
}

func toAdyenSplits(in []pay.Split) []checkout.Split {
	out := make([]checkout.Split, 0, len(in))
	for _, s := range in {
		sp := checkout.Split{Amount: &checkout.SplitAmount{Value: s.Amount.Amount}}
		if s.Reference != "" {
			ref := s.Reference
			sp.Reference = &ref
		}
		switch s.Role {
		case pay.SplitSeller:
			acct := s.Account
			sp.Type, sp.Account = "BalanceAccount", &acct
		case pay.SplitPlatform:
			sp.Type = "Commission"
		}
		out = append(out, sp)
	}
	return out
}

// mapLinkStatus : completed → succeeded ; expired → expired ; active et
// paymentPending → pending.
func mapLinkStatus(s string) pay.Status {
	switch s {
	case "completed":
		return pay.StatusSucceeded
	case "expired":
		return pay.StatusExpired
	default:
		return pay.StatusPending
	}
}

// GetPayment relit un lien de paiement par son id (Checkout.ID). Le lien ne
// porte pas la PSP reference : récupère-la via le webhook AUTHORISATION
// (Payment.TransactionID). Outil de réconciliation : Adyen n'envoie pas de
// webhook à l'expiration d'un lien.
func (c *Client) GetPayment(ctx context.Context, id string) (*pay.Payment, error) {
	if id == "" {
		return nil, errors.New("adyen: payment link id is required")
	}
	resp, httpRes, err := c.api.PaymentLinksApi.GetPaymentLink(ctx, c.api.PaymentLinksApi.GetPaymentLinkInput(id))
	if err != nil {
		return nil, wrapErr(err, httpRes)
	}
	p := &pay.Payment{
		Provider:  c.Name(),
		ID:        resp.Id,
		Reference: resp.Reference,
		Amount:    pay.New(resp.Amount.Value, resp.Amount.Currency),
		Status:    mapLinkStatus(resp.Status),
	}
	return p, nil
}

// Expire désactive un lien (Checkout.ID) pour empêcher tout paiement ultérieur.
func (c *Client) Expire(ctx context.Context, paymentID string) error {
	in := c.api.PaymentLinksApi.UpdatePaymentLinkInput(paymentID).
		UpdatePaymentLinkRequest(checkout.UpdatePaymentLinkRequest{Status: "expired"})
	_, httpRes, err := c.api.PaymentLinksApi.UpdatePaymentLink(ctx, in)
	if err != nil {
		return wrapErr(err, httpRes)
	}
	return nil
}

// Refund rembourse un paiement. ATTENTION : paymentID est la PSP reference du
// paiement (Payment.TransactionID de l'événement payment.succeeded), pas
// l'id du lien. amount nil = remboursement total via "refund or cancel"
// (Adyen choisit entre annulation et remboursement selon l'état de capture).
// L'opération est asynchrone : Adyen confirme plus tard par un webhook REFUND,
// ignoré par ParseWebhook (suis tes remboursements dans ton app).
func (c *Client) Refund(ctx context.Context, paymentID string, amount *pay.Money) error {
	if paymentID == "" {
		return errors.New("adyen: PSP reference is required to refund")
	}
	if amount == nil {
		in := c.api.ModificationsApi.RefundOrCancelPaymentInput(paymentID).
			PaymentReversalRequest(checkout.PaymentReversalRequest{MerchantAccount: c.cfg.MerchantAccount})
		_, httpRes, err := c.api.ModificationsApi.RefundOrCancelPayment(ctx, in)
		if err != nil {
			return wrapErr(err, httpRes)
		}
		return nil
	}
	in := c.api.ModificationsApi.RefundCapturedPaymentInput(paymentID).
		PaymentRefundRequest(checkout.PaymentRefundRequest{
			MerchantAccount: c.cfg.MerchantAccount,
			Amount:          checkout.Amount{Currency: amount.Currency, Value: amount.Amount},
		})
	_, httpRes, err := c.api.ModificationsApi.RefundCapturedPayment(ctx, in)
	if err != nil {
		return wrapErr(err, httpRes)
	}
	return nil
}

// Capture encaisse un paiement autorisé (capture manuelle). PaymentID est la PSP
// reference de payment.authorized (Payment.TransactionID). Le montant est
// OBLIGATOIRE : Adyen n'accepte pas de capture sans montant, et deviner le total
// ferait capturer le mauvais. Asynchrone : le résultat arrive par webhook CAPTURE
// (payment.succeeded) ou CAPTURE_FAILED (payment.capture_failed).
//
// Une capture partielle annule le reste de l'autorisation, sauf si ton compte
// autorise les captures partielles multiples. Capture d'un montant supérieur à
// l'autorisé : refusée par Adyen. Passé le délai d'autorisation (EXPIRE), plus de capture.
func (c *Client) Capture(ctx context.Context, req pay.CaptureRequest) error {
	switch {
	case req.PaymentID == "":
		return errors.New("adyen: PaymentID (PSP reference) is required to capture")
	case !req.Amount.IsPositive() || req.Amount.Currency == "":
		return errors.New("adyen: capture needs an explicit positive Amount with a currency")
	case req.Reference == "":
		return errors.New("adyen: capture Reference is required (idempotency key)")
	}
	ref := req.Reference
	in := c.api.ModificationsApi.CaptureAuthorisedPaymentInput(req.PaymentID).
		IdempotencyKey(key("pay-capture:" + req.Reference)).
		PaymentCaptureRequest(checkout.PaymentCaptureRequest{
			MerchantAccount: c.cfg.MerchantAccount,
			Amount:          checkout.Amount{Currency: req.Amount.Currency, Value: req.Amount.Amount},
			Reference:       &ref,
		})
	_, httpRes, err := c.api.ModificationsApi.CaptureAuthorisedPayment(ctx, in)
	if err != nil {
		return wrapErr(err, httpRes)
	}
	return nil
}

// Void annule une autorisation non capturée et libère les fonds du client.
// Adyen ne l'autorise que pour un paiement en capture manuelle ou différée.
// Asynchrone : confirmé par le webhook CANCELLATION (payment.canceled).
func (c *Client) Void(ctx context.Context, paymentID, reference string) error {
	if paymentID == "" || reference == "" {
		return errors.New("adyen: PSP reference and reference are required to void")
	}
	in := c.api.ModificationsApi.CancelAuthorisedPaymentByPspReferenceInput(paymentID).
		IdempotencyKey(key("pay-void:" + reference)).
		PaymentCancelRequest(checkout.PaymentCancelRequest{MerchantAccount: c.cfg.MerchantAccount, Reference: &reference})
	_, httpRes, err := c.api.ModificationsApi.CancelAuthorisedPaymentByPspReference(ctx, in)
	if err != nil {
		return wrapErr(err, httpRes)
	}
	return nil
}

func wrapErr(err error, res *http.Response) error {
	pe := &pay.Error{Provider: Name, Message: err.Error()} // le nom configuré n'est pas connu ici ; Provider reste "adyen"
	var ae common.APIError
	var ap *common.APIError
	switch {
	case errors.As(err, &ae):
		pe.Code, pe.Message = ae.Code, firstNonEmpty(ae.Message, ae.Err)
		pe.HTTPStatus = int(ae.Status)
	case errors.As(err, &ap) && ap != nil:
		pe.Code, pe.Message = ap.Code, firstNonEmpty(ap.Message, ap.Err)
		pe.HTTPStatus = int(ap.Status)
	}
	if res != nil && pe.HTTPStatus == 0 {
		pe.HTTPStatus = res.StatusCode
	}
	switch {
	case pe.HTTPStatus == 0: // pas de réponse HTTP : réseau, timeout, DNS...
		pe.Retryable = true
		pe.Err = err
	case pe.HTTPStatus == http.StatusNotFound:
		pe.Err = pay.ErrNotFound
	case pe.HTTPStatus == http.StatusTooManyRequests || pe.HTTPStatus >= 500:
		pe.Retryable = true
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

// WebhookAck : corps de réponse imposé par Adyen sur chaque notification.
func (c *Client) WebhookAck() []byte { return []byte("[accepted]") }

func (c *Client) checkBasicAuth(h http.Header) error {
	if c.cfg.WebhookUsername == "" && c.cfg.WebhookPassword == "" {
		return nil
	}
	r := http.Request{Header: h}
	u, p, ok := r.BasicAuth()
	if !ok ||
		subtle.ConstantTimeCompare([]byte(u), []byte(c.cfg.WebhookUsername)) != 1 ||
		subtle.ConstantTimeCompare([]byte(p), []byte(c.cfg.WebhookPassword)) != 1 {
		return fmt.Errorf("%w: basic auth", pay.ErrInvalidSignature)
	}
	return nil
}

// ParseWebhookBatch vérifie (Basic auth si configuré, puis HMAC de CHAQUE
// notification, y compris celles qu'on ignore) et normalise une requête
// webhook Adyen. Événements gérés : AUTHORISATION success=true →
// payment.succeeded ; AUTHORISATION success=false → payment.failed
// (tentative : le lien reste payable, statut pending). REFUND / REFUND_FAILED →
// refund.succeeded / refund.failed. NOTIFICATION_OF_CHARGEBACK et CHARGEBACK →
// dispute.opened (CHARGEBACK : fonds débités), CHARGEBACK_REVERSED → dispute.won,
// SECOND_CHARGEBACK → dispute.lost. Refunds et litiges portent
// Payment.TransactionID = PSP reference du paiement d'origine. Les autres
// (CAPTURE, REPORT_AVAILABLE...) sont ignorés.
//
// Event.ID = "<pspReference>:<eventCode>:<success>".
func (c *Client) ParseWebhookBatch(body []byte, h http.Header) ([]*pay.Event, error) {
	if err := c.checkBasicAuth(h); err != nil {
		return nil, err
	}
	if c.cfg.HMACKey == "" {
		return nil, errors.New("adyen: HMACKey is not configured")
	}
	n, err := webhook.HandleRequest(string(body))
	if err != nil {
		return nil, fmt.Errorf("adyen: decode webhook: %w", err)
	}
	items := n.GetNotificationItems()
	if len(items) == 0 {
		return nil, pay.ErrIgnoredEvent
	}
	for _, it := range items { // tout vérifier avant de traiter quoi que ce soit
		if it == nil || !hmacvalidator.ValidateHmac(*it, c.cfg.HMACKey) {
			return nil, pay.ErrInvalidSignature
		}
	}

	var events []*pay.Event
	for _, it := range items {
		if ev := c.toEvent(it, body); ev != nil {
			events = append(events, ev)
		}
	}
	if len(events) == 0 {
		return nil, pay.ErrIgnoredEvent
	}
	return events, nil
}

// ParseWebhook satisfait pay.Provider pour les usages hors WebhookHandler.
// Préfère ParseWebhookBatch : une requête Adyen peut porter plusieurs événements.
func (c *Client) ParseWebhook(body []byte, h http.Header) (*pay.Event, error) {
	events, err := c.ParseWebhookBatch(body, h)
	if err != nil {
		return nil, err
	}
	if len(events) != 1 {
		return nil, fmt.Errorf("adyen: webhook carries %d events, use ParseWebhookBatch", len(events))
	}
	return events[0], nil
}

// modificationAction lit additionalData["modification.action"] ("cancel" ou "refund")
// des notifications CANCEL_OR_REFUND. Vide si absent.
func modificationAction(it *webhook.NotificationRequestItem) string {
	if it.AdditionalData == nil {
		return ""
	}
	v, _ := (*it.AdditionalData)["modification.action"].(string)
	return v
}

// toEvent normalise une notification ; nil = événement non géré.
func (c *Client) toEvent(it *webhook.NotificationRequestItem, body []byte) *pay.Event {
	name := c.Name()
	ok := it.Success == "true"
	ev := &pay.Event{
		ID:       it.PspReference + ":" + it.EventCode + ":" + it.Success,
		Provider: name,
		Raw:      append([]byte(nil), body...),
	}
	amt := pay.New(it.Amount.Value, it.Amount.Currency)
	// notifications de modification (capture, annulation, remboursement, litige) :
	// le paiement d'origine est désigné par originalReference.
	orig := pay.Payment{Provider: name, ID: it.OriginalReference, Reference: it.MerchantReference, TransactionID: it.OriginalReference, Amount: amt}

	switch it.EventCode {
	case webhook.EventCodeAuthorisation:
		p := pay.Payment{
			Provider:      name,
			ID:            it.PspReference,
			Reference:     it.MerchantReference,
			Amount:        amt,
			TransactionID: it.PspReference,
			Status:        pay.StatusPending,
		}
		switch {
		case ok && c.cfg.ManualCapture:
			// fonds réservés, pas encaissés : ne livre rien avant payment.succeeded (CAPTURE)
			ev.Type, p.Status = pay.EventPaymentAuthorized, pay.StatusAuthorized
		case ok:
			ev.Type, p.Status = pay.EventPaymentSucceeded, pay.StatusSucceeded
			if it.EventDate != nil {
				p.PaidAt = *it.EventDate
			}
		default:
			ev.Type = pay.EventPaymentFailed
			p.FailureCode = "refused"
			p.FailureMessage = it.Reason
		}
		ev.Payment = p

	case webhook.EventCodeCapture:
		if !c.cfg.ManualCapture {
			return nil // capture automatique : payment.succeeded est déjà venu avec AUTHORISATION
		}
		if !ok {
			ev.Type = pay.EventPaymentCaptureFailed
			orig.Status, orig.FailureCode, orig.FailureMessage = pay.StatusAuthorized, "capture_failed", it.Reason
			ev.Payment = orig
			break
		}
		ev.Type, orig.Status = pay.EventPaymentSucceeded, pay.StatusSucceeded
		if it.EventDate != nil {
			orig.PaidAt = *it.EventDate
		}
		ev.Payment = orig

	case webhook.EventCodeCaptureFailed:
		// peut suivre un CAPTURE réussi : l'argent n'est pas (ou plus) encaissé.
		// Adyen retente seul les échecs techniques (jusqu'à 10 jours ouvrés).
		ev.Type = pay.EventPaymentCaptureFailed
		orig.Status, orig.FailureCode = pay.StatusAuthorized, "capture_failed"
		ev.Payment = orig

	case webhook.EventCodeCancellation:
		if !ok {
			return nil
		}
		ev.Type, orig.Status = pay.EventPaymentCanceled, pay.StatusCanceled
		ev.Payment = orig

	case webhook.EventCodeExpire: // la part non capturée de l'autorisation a expiré
		ev.Type, orig.Status = pay.EventPaymentExpired, pay.StatusExpired
		ev.Payment = orig

	case webhook.EventCodeCancelOrRefund: // résultat de Refund(psp, nil) : Adyen a annulé OU remboursé
		switch {
		case modificationAction(it) == "refund" && ok:
			ev.Type = pay.EventRefundSucceeded
		case modificationAction(it) == "refund":
			ev.Type = pay.EventRefundFailed
		case modificationAction(it) == "cancel" && ok:
			ev.Type, orig.Status = pay.EventPaymentCanceled, pay.StatusCanceled
			ev.Payment = orig
			return ev
		default: // action absente ou inconnue : on n'invente rien
			return nil
		}
		ev.Payment = orig
		ev.Refund = &pay.Refund{ID: it.PspReference, Amount: amt, Reason: it.Reason}

	case webhook.EventCodeRefund, webhook.EventCodeRefundFailed:
		ev.Type = pay.EventRefundSucceeded
		if !ok || it.EventCode == webhook.EventCodeRefundFailed {
			ev.Type = pay.EventRefundFailed
		}
		ev.Payment = orig
		ev.Refund = &pay.Refund{ID: it.PspReference, Amount: amt, Reason: it.Reason}

	case webhook.EventCodeNotificationOfChargeback, webhook.EventCodeChargeback,
		webhook.EventCodeChargebackReversed, webhook.EventCodeSecondChargeback:
		// Adyen n'a pas d'id de litige stable entre ces événements : on utilise la
		// PSP reference du paiement d'origine.
		d := &pay.Dispute{ID: it.OriginalReference, Amount: amt, Reason: it.Reason, Status: pay.DisputeOpen}
		switch it.EventCode {
		case webhook.EventCodeNotificationOfChargeback:
			ev.Type = pay.EventDisputeOpened
		case webhook.EventCodeChargeback:
			ev.Type, d.FundsWithdrawn = pay.EventDisputeOpened, ok
		case webhook.EventCodeChargebackReversed:
			if !ok {
				return nil
			}
			ev.Type, d.Status = pay.EventDisputeWon, pay.DisputeWon
		case webhook.EventCodeSecondChargeback:
			ev.Type, d.Status, d.FundsWithdrawn = pay.EventDisputeLost, pay.DisputeLost, ok
		}
		ev.Payment, ev.Dispute = orig, d

	default:
		return nil
	}
	return ev
}
