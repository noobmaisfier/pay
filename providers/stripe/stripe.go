// Package stripe est l'adapter Stripe (Checkout Sessions) pour le package pay.
// Il utilise le SDK officiel stripe-go ; c'est un module Go séparé pour que les
// apps qui n'utilisent pas Stripe ne tirent pas cette dépendance.
package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/noobmaisfier/pay"
	stripe "github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"
)

const Name = "stripe"

// Config configure un client Stripe (un client = un compte Stripe).
type Config struct {
	SecretKey     string // sk_live_... / sk_test_... Obligatoire.
	WebhookSecret string // whsec_... du endpoint webhook.
	// Backends permet d'injecter un backend de test (httptest). Nil en prod.
	Backends *stripe.Backends
	// WebhookTolerance : fenêtre de validité du timestamp (défaut 5 min).
	WebhookTolerance time.Duration
}

// Client implémente pay.Provider, pay.Refunder, pay.Expirer, pay.NativeSplitter
// (un vendeur par paiement) et pay.Payouter (transferts Connect).
type Client struct {
	cfg Config
	sc  *stripe.Client
}

var (
	_ pay.Provider       = (*Client)(nil)
	_ pay.Refunder       = (*Client)(nil)
	_ pay.Expirer        = (*Client)(nil)
	_ pay.NativeSplitter = (*Client)(nil)
	_ pay.Payouter       = (*Client)(nil)
)

func New(cfg Config) (*Client, error) {
	if cfg.SecretKey == "" {
		return nil, errors.New("stripe: SecretKey is required")
	}
	var opts []stripe.ClientOption
	if cfg.Backends != nil {
		opts = append(opts, stripe.WithBackends(cfg.Backends))
	}
	if cfg.WebhookTolerance <= 0 {
		cfg.WebhookTolerance = webhook.DefaultTolerance
	}
	return &Client{cfg: cfg, sc: stripe.NewClient(cfg.SecretKey, opts...)}, nil
}

func (c *Client) Name() string { return Name }

// CreateCheckout crée une Checkout Session en mode "payment" (paiement unique).
// Les abonnements Stripe ne sont pas encore exposés par le cœur pay.
func (c *Client) CreateCheckout(ctx context.Context, req pay.CheckoutRequest) (*pay.Checkout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	name := req.Description
	if name == "" {
		name = req.Reference
	}
	meta := make(map[string]string, len(req.Metadata)+1)
	for k, v := range req.Metadata {
		meta[k] = v
	}
	meta["pay_reference"] = req.Reference

	params := &stripe.CheckoutSessionCreateParams{
		Mode:              stripe.String("payment"),
		SuccessURL:        stripe.String(req.SuccessURL),
		CancelURL:         stripe.String(req.CancelURL),
		ClientReferenceID: stripe.String(req.Reference),
		Metadata:          meta,
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{{
			Quantity: stripe.Int64(1),
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
				Currency:   stripe.String(strings.ToLower(req.Amount.Currency)),
				UnitAmount: stripe.Int64(req.Amount.Amount),
				ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{
					Name: stripe.String(name),
				},
			},
		}},
	}
	pid := &stripe.CheckoutSessionCreatePaymentIntentDataParams{Metadata: meta}
	params.PaymentIntentData = pid
	if len(req.Splits) > 0 {
		if !c.CanSplit(req.Splits) {
			return nil, fmt.Errorf("%w: stripe splits at charge time need exactly one seller; use Payout (transfers) for several", pay.ErrUnsupported)
		}
		for _, sp := range req.Splits {
			switch sp.Role {
			case pay.SplitSeller:
				pid.TransferData = &stripe.CheckoutSessionCreatePaymentIntentDataTransferDataParams{
					Destination: stripe.String(sp.Account),
				}
			case pay.SplitPlatform:
				pid.ApplicationFeeAmount = stripe.Int64(sp.Amount.Amount)
			}
		}
	}
	if req.CustomerEmail != "" {
		params.CustomerEmail = stripe.String(req.CustomerEmail)
	}
	if req.IdempotencyKey != "" {
		params.SetIdempotencyKey(req.IdempotencyKey)
	}

	s, err := c.sc.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return nil, wrapErr(err)
	}
	co := &pay.Checkout{Provider: Name, ID: s.ID, URL: s.URL}
	if s.ExpiresAt > 0 {
		co.ExpiresAt = time.Unix(s.ExpiresAt, 0)
	}
	return co, nil
}

func (c *Client) GetPayment(ctx context.Context, id string) (*pay.Payment, error) {
	s, err := c.sc.V1CheckoutSessions.Retrieve(ctx, id, nil)
	if err != nil {
		return nil, wrapErr(err)
	}
	p := toPayment(s)
	return &p, nil
}

// Refund rembourse le PaymentIntent de la session. amount nil = total.
func (c *Client) Refund(ctx context.Context, paymentID string, amount *pay.Money) error {
	s, err := c.sc.V1CheckoutSessions.Retrieve(ctx, paymentID, nil)
	if err != nil {
		return wrapErr(err)
	}
	if s.PaymentIntent == nil || s.PaymentIntent.ID == "" {
		return fmt.Errorf("stripe: session %s has no payment to refund", paymentID)
	}
	params := &stripe.RefundCreateParams{PaymentIntent: stripe.String(s.PaymentIntent.ID)}
	if amount != nil {
		if !strings.EqualFold(string(s.Currency), amount.Currency) {
			return fmt.Errorf("stripe: refund currency %s does not match payment currency %s", amount.Currency, strings.ToUpper(string(s.Currency)))
		}
		params.Amount = stripe.Int64(amount.Amount)
	}
	if _, err := c.sc.V1Refunds.Create(ctx, params); err != nil {
		return wrapErr(err)
	}
	return nil
}

// Expire clôture une session ouverte.
func (c *Client) Expire(ctx context.Context, paymentID string) error {
	if _, err := c.sc.V1CheckoutSessions.Expire(ctx, paymentID, nil); err != nil {
		return wrapErr(err)
	}
	return nil
}

func toPayment(s *stripe.CheckoutSession) pay.Payment {
	p := pay.Payment{
		Provider:  Name,
		ID:        s.ID,
		Reference: s.ClientReferenceID,
		Amount:    pay.New(s.AmountTotal, string(s.Currency)),
		Status:    pay.StatusPending,
	}
	if s.PaymentIntent != nil {
		p.TransactionID = s.PaymentIntent.ID // relie les événements refund.*/dispute.* à ce paiement
	}
	if s.Created > 0 {
		p.CreatedAt = time.Unix(s.Created, 0)
	}
	switch {
	case s.PaymentStatus == stripe.CheckoutSessionPaymentStatusPaid ||
		s.PaymentStatus == stripe.CheckoutSessionPaymentStatusNoPaymentRequired:
		p.Status = pay.StatusSucceeded
	case s.Status == stripe.CheckoutSessionStatusExpired:
		p.Status = pay.StatusExpired
	}
	return p
}

// ParseWebhook vérifie la signature Stripe-Signature puis normalise.
// Gère : checkout.session.completed (si payé), .async_payment_succeeded,
// .async_payment_failed (tentative, reste pending) et .expired.
// Gère aussi refund.created/updated (→ refund.succeeded / refund.failed) et
// charge.dispute.created/closed (→ dispute.opened / won / lost) ; ceux-ci
// portent Payment.TransactionID = PaymentIntent. Les autres événements
// renvoient pay.ErrIgnoredEvent.
func (c *Client) ParseWebhook(body []byte, h http.Header) (*pay.Event, error) {
	if c.cfg.WebhookSecret == "" {
		return nil, errors.New("stripe: WebhookSecret is not configured")
	}
	ev, err := webhook.ConstructEventWithOptions(body, h.Get("Stripe-Signature"), c.cfg.WebhookSecret,
		webhook.ConstructEventOptions{
			Tolerance: c.cfg.WebhookTolerance,
			// la version d'API du compte peut différer de celle du SDK ; on ne lit que des champs stables
			IgnoreAPIVersionMismatch: true,
		})
	if err != nil {
		if errors.Is(err, webhook.ErrInvalidHeader) || errors.Is(err, webhook.ErrNoValidSignature) ||
			errors.Is(err, webhook.ErrNotSigned) || errors.Is(err, webhook.ErrTooOld) {
			return nil, fmt.Errorf("%w: %v", pay.ErrInvalidSignature, err)
		}
		return nil, fmt.Errorf("stripe: parse webhook: %w", err)
	}

	if ev.Data == nil {
		return nil, errors.New("stripe: event without data")
	}
	switch ev.Type {
	case "refund.created", "refund.updated":
		return c.refundEvent(ev, body)
	case "charge.dispute.created", "charge.dispute.closed":
		return c.disputeEvent(ev, body)
	}

	var et pay.EventType
	switch ev.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		et = pay.EventPaymentSucceeded
	case "checkout.session.async_payment_failed":
		et = pay.EventPaymentFailed
	case "checkout.session.expired":
		et = pay.EventPaymentExpired
	default:
		return nil, pay.ErrIgnoredEvent
	}

	var s stripe.CheckoutSession
	if err := json.Unmarshal(ev.Data.Raw, &s); err != nil {
		return nil, fmt.Errorf("stripe: decode session: %w", err)
	}
	p := toPayment(&s)

	switch et {
	case pay.EventPaymentSucceeded:
		// "completed" avec un moyen asynchrone (virement, SEPA...) : pas encore payé,
		// on attend async_payment_succeeded.
		if p.Status != pay.StatusSucceeded {
			return nil, pay.ErrIgnoredEvent
		}
		p.PaidAt = time.Unix(ev.Created, 0)
	case pay.EventPaymentFailed:
		p.Status = pay.StatusPending
	case pay.EventPaymentExpired:
		p.Status = pay.StatusExpired
	}
	return &pay.Event{ID: ev.ID, Provider: Name, Type: et, Payment: p, Raw: append([]byte(nil), body...)}, nil
}

func wrapErr(err error) error {
	var se *stripe.Error
	if !errors.As(err, &se) {
		return &pay.Error{Provider: Name, Message: "request failed", Retryable: true, Err: err}
	}
	pe := &pay.Error{
		Provider:   Name,
		Code:       string(se.Code),
		Message:    se.Msg,
		HTTPStatus: se.HTTPStatusCode,
		Retryable:  se.HTTPStatusCode == http.StatusTooManyRequests || se.HTTPStatusCode >= 500,
	}
	if se.HTTPStatusCode == http.StatusNotFound {
		pe.Err = pay.ErrNotFound
	}
	return pe
}

// refundEvent : refund.created / refund.updated. Le même remboursement peut
// produire plusieurs événements : déduplique sur Refund.ID + type côté app.
func (c *Client) refundEvent(ev stripe.Event, body []byte) (*pay.Event, error) {
	var r stripe.Refund
	if err := json.Unmarshal(ev.Data.Raw, &r); err != nil {
		return nil, fmt.Errorf("stripe: decode refund: %w", err)
	}
	var et pay.EventType
	switch r.Status {
	case stripe.RefundStatusSucceeded:
		et = pay.EventRefundSucceeded
	case stripe.RefundStatusFailed, stripe.RefundStatusCanceled:
		et = pay.EventRefundFailed
	default: // pending : on attend l'issue
		return nil, pay.ErrIgnoredEvent
	}
	reason := string(r.Reason)
	if et == pay.EventRefundFailed && r.FailureReason != "" {
		reason = string(r.FailureReason)
	}
	return &pay.Event{
		ID:       ev.ID,
		Provider: Name,
		Type:     et,
		Payment:  pay.Payment{Provider: Name, TransactionID: paymentRef(r.PaymentIntent, r.Charge)},
		Refund:   &pay.Refund{ID: r.ID, Amount: pay.New(r.Amount, string(r.Currency)), Reason: reason},
		Raw:      append([]byte(nil), body...),
	}, nil
}

// disputeEvent : charge.dispute.created (ouvert, fonds débités sauf simple
// demande d'information "warning_*") et charge.dispute.closed (won / lost).
func (c *Client) disputeEvent(ev stripe.Event, body []byte) (*pay.Event, error) {
	var d stripe.Dispute
	if err := json.Unmarshal(ev.Data.Raw, &d); err != nil {
		return nil, fmt.Errorf("stripe: decode dispute: %w", err)
	}
	status := string(d.Status)
	out := &pay.Dispute{
		ID:     d.ID,
		Amount: pay.New(d.Amount, string(d.Currency)),
		Reason: string(d.Reason),
	}
	if d.EvidenceDetails != nil && d.EvidenceDetails.DueBy > 0 {
		out.RespondBy = time.Unix(d.EvidenceDetails.DueBy, 0)
	}

	var et pay.EventType
	switch {
	case ev.Type == "charge.dispute.created":
		et = pay.EventDisputeOpened
		out.Status = pay.DisputeOpen
		out.FundsWithdrawn = !strings.HasPrefix(status, "warning_")
	case status == string(stripe.DisputeStatusWon):
		et, out.Status = pay.EventDisputeWon, pay.DisputeWon // fonds restitués
	case status == string(stripe.DisputeStatusLost):
		et, out.Status, out.FundsWithdrawn = pay.EventDisputeLost, pay.DisputeLost, true
	default: // warning_closed, prevented...
		return nil, pay.ErrIgnoredEvent
	}
	return &pay.Event{
		ID:       ev.ID,
		Provider: Name,
		Type:     et,
		Payment:  pay.Payment{Provider: Name, TransactionID: paymentRef(d.PaymentIntent, d.Charge)},
		Dispute:  out,
		Raw:      append([]byte(nil), body...),
	}, nil
}

// paymentRef : PaymentIntent de préférence (c'est ce que stocke
// Payment.TransactionID), sinon l'id du charge.
func paymentRef(pi *stripe.PaymentIntent, ch *stripe.Charge) string {
	if pi != nil && pi.ID != "" {
		return pi.ID
	}
	if ch != nil {
		return ch.ID
	}
	return ""
}

// ---- Splits & reversements (Connect) ---------------------------------------

// CanSplit : Stripe répartit dans le paiement (destination charge +
// application fee) pour UN vendeur et, au plus, une commission plateforme.
// Plusieurs vendeurs → reverse après encaissement avec Payout (transferts).
// Prérequis : le vendeur est un compte connecté Stripe Connect (acct_...).
// Vérifie que Connect est disponible dans le pays de tes vendeurs.
func (c *Client) CanSplit(splits []pay.Split) bool {
	sellers, platforms := 0, 0
	for _, s := range splits {
		switch s.Role {
		case pay.SplitSeller:
			sellers++
		case pay.SplitPlatform:
			platforms++
		}
	}
	return sellers == 1 && platforms <= 1
}

// Payout transfère Amount vers un compte connecté (Recipient.Account = acct_...)
// depuis ton solde Stripe : c'est le mode "separate charges and transfers",
// utile pour plusieurs vendeurs par commande. Idempotent : la Reference sert de
// clé d'idempotence Stripe. Le transfert est immédiat ; Stripe verse ensuite au
// vendeur selon son calendrier.
func (c *Client) Payout(ctx context.Context, req pay.PayoutRequest) (*pay.Payout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(req.Recipient.Account, "acct_") {
		return nil, errors.New("stripe: Recipient.Account must be a connected account id (acct_...)")
	}
	meta := map[string]string{"pay_reference": req.Reference}
	for k, v := range req.Metadata {
		meta[k] = v
	}
	params := &stripe.TransferCreateParams{
		Amount:      stripe.Int64(req.Amount.Amount),
		Currency:    stripe.String(strings.ToLower(req.Amount.Currency)),
		Destination: stripe.String(req.Recipient.Account),
		Metadata:    meta,
	}
	if req.Description != "" {
		params.Description = stripe.String(req.Description)
	}
	if g := req.Metadata["transfer_group"]; g != "" {
		params.TransferGroup = stripe.String(g)
	}
	params.SetIdempotencyKey("pay-payout-" + req.Reference)
	t, err := c.sc.V1Transfers.Create(ctx, params)
	if err != nil {
		return nil, wrapErr(err)
	}
	return transferToPayout(t, req.Reference), nil
}

// GetPayout relit un transfert par son id ("tr_...").
func (c *Client) GetPayout(ctx context.Context, id string) (*pay.Payout, error) {
	t, err := c.sc.V1Transfers.Retrieve(ctx, id, nil)
	if err != nil {
		return nil, wrapErr(err)
	}
	return transferToPayout(t, t.Metadata["pay_reference"]), nil
}

func transferToPayout(t *stripe.Transfer, ref string) *pay.Payout {
	p := &pay.Payout{
		Provider:  Name,
		ID:        t.ID,
		Reference: ref,
		Amount:    pay.New(t.Amount, string(t.Currency)),
		Status:    pay.PayoutSucceeded,
	}
	if t.Created > 0 {
		p.CreatedAt = time.Unix(t.Created, 0)
	}
	if t.Reversed {
		p.Status = pay.PayoutReversed
	}
	return p
}
