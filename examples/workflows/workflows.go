// Package workflows contient les extraits de code cités dans llms-full.txt.
//
// Ils sont COMPILÉS (go vet ./...) pour que la documentation ne dérive pas du code :
// les blocs entre "// BEGIN nom" et "// END nom" sont insérés tels quels par
// tools/gen_llms_full.py. Les fonctions de la section "TON APP" représentent tes
// requêtes qlx et ton code métier : elles sont volontairement vides ici.
package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/billing"
	"github.com/noobmaisfier/pay/marketplace"
	"github.com/noobmaisfier/pay/payhttp"
	"github.com/noobmaisfier/pay/providers/paydunya"
	"github.com/noobmaisfier/pay/providers/wave"
)

// ───────────────────────────── TON APP (qlx, métier) ─────────────────────────────

type order struct {
	Reference string
	TotalXOF  int64
	Email     string
}

func userFromRequest(*http.Request) string                                      { return "" }
func loadOrder(context.Context, string, string) (*order, error)                 { return nil, nil }
func orderOwnedBy(context.Context, string, string, string) (bool, error)        { return true, nil }
func insertPaymentEvent(context.Context, *pay.Event) (inserted bool, err error) { return true, nil }
func markOrderPaid(context.Context, string, string, time.Time) error            { return nil }
func markOrderStatus(context.Context, string, pay.Status) error                 { return nil }
func alertOps(context.Context, string, *pay.Event)                              {}
func savePlan(context.Context, string, *marketplace.Plan) error                 { return nil }
func loadPlan(context.Context, string) (*marketplace.Plan, error)               { return nil, nil }
func loadShares(context.Context, string) ([]marketplace.Share, error)           { return nil, nil }
func orderRefByTransaction(context.Context, string, string) (string, error)     { return "", nil }
func insertLedger(context.Context, []marketplace.Entry) error                   { return nil }
func listLedger(context.Context, string) ([]marketplace.Entry, error)           { return nil, nil }
func claimPayout(context.Context, string) (bool, error)                         { return true, nil }
func listOpenPayouts(context.Context) ([]marketplace.PayoutRecord, error)       { return nil, nil }
func setPayoutStatus(context.Context, string, string, *pay.Payout) error        { return nil }
func loadSubscription(context.Context, string) (billing.Subscription, error) {
	return billing.Subscription{}, nil
}
func saveSubscription(context.Context, billing.Subscription) error          { return nil }
func listLiveSubscriptions(context.Context) ([]billing.Subscription, error) { return nil, nil }
func sendPaymentLink(context.Context, string, string, *pay.Checkout) error  { return nil }
func notifyCustomer(context.Context, string, string) error                  { return nil }
func customerEmail(context.Context, string) string                          { return "" }

// ───────────────────────────────── EXTRAITS ──────────────────────────────────────

// BEGIN setup
// Assemble providers, routeur, webhooks et routes du client TypeScript.
func Setup() (*pay.Router, http.Handler, error) {
	waveClient, err := wave.New(wave.Config{
		APIKey:        os.Getenv("WAVE_API_KEY"),
		SigningSecret: os.Getenv("WAVE_SIGNING_SECRET"), // request signing, recommandé
		WebhookSecret: os.Getenv("WAVE_WEBHOOK_SECRET"),
	})
	if err != nil {
		return nil, nil, err
	}
	paydunyaClient, err := paydunya.New(paydunya.Config{
		MasterKey:   os.Getenv("PAYDUNYA_MASTER_KEY"),
		PrivateKey:  os.Getenv("PAYDUNYA_PRIVATE_KEY"),
		Token:       os.Getenv("PAYDUNYA_TOKEN"),
		StoreName:   "Ma boutique",
		CallbackURL: "https://api.shop.sn/webhooks/paydunya", // endpoint IPN
	})
	if err != nil {
		return nil, nil, err
	}

	router := pay.NewRouter(waveClient, paydunyaClient).
		Route(pay.Currency("XOF"), "wave", "paydunya"). // bascule sur PayDunya si Wave est indisponible
		Default("wave")

	mux := http.NewServeMux()
	// un seul endpoint webhook pour tous les providers : /webhooks/wave, /webhooks/paydunya...
	mux.Handle("POST /webhooks/{provider}", &pay.WebhookHandler{
		Resolve: func(r *http.Request) (pay.Provider, error) { return router.Provider(r.PathValue("provider")) },
		OnEvent: OnEvent,
	})
	// routes appelées par le client TypeScript
	mux.Handle("POST /api/pay/checkouts", payhttp.CheckoutHandler(router, ResolveCheckout))
	mux.Handle("GET /api/pay/payments/{provider}/{id}", payhttp.PaymentHandler(router, AuthorizePaymentRead))
	return router, mux, nil
}

// END setup

// BEGIN resolve_checkout
// ResolveCheckout : le navigateur envoie {"orderId":"42"}, JAMAIS un prix. Le montant vient de ta base.
func ResolveCheckout(ctx context.Context, r *http.Request, body json.RawMessage) (pay.CheckoutRequest, error) {
	user := userFromRequest(r) // ton authentification (cookie, JWT...)
	if user == "" {
		return pay.CheckoutRequest{}, &payhttp.Error{Status: 401, Code: "unauthenticated", Message: "sign in first"}
	}
	var in struct {
		OrderID string `json:"orderId"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.OrderID == "" {
		return pay.CheckoutRequest{}, &payhttp.Error{Status: 400, Code: "invalid_order", Message: "orderId is required"}
	}
	o, err := loadOrder(ctx, in.OrderID, user) // requête qlx qui vérifie aussi le propriétaire
	if err != nil || o == nil {
		return pay.CheckoutRequest{}, &payhttp.Error{Status: 404, Code: "order_not_found", Message: "unknown order"}
	}
	return pay.CheckoutRequest{
		Reference:     o.Reference, // reviendra dans Event.Payment.Reference
		Amount:        pay.XOF(o.TotalXOF),
		Description:   "Commande " + o.Reference,
		SuccessURL:    "https://shop.sn/orders/" + in.OrderID + "?paid=1",
		CancelURL:     "https://shop.sn/orders/" + in.OrderID,
		CustomerEmail: o.Email,
	}, nil
}

// AuthorizePaymentRead : sans cette fonction, n'importe qui lirait n'importe quel paiement.
func AuthorizePaymentRead(ctx context.Context, r *http.Request, provider, paymentID string) error {
	user := userFromRequest(r)
	ok, err := orderOwnedBy(ctx, user, provider, paymentID)
	if err != nil || !ok {
		return &payhttp.Error{Status: 403, Code: "forbidden", Message: "not your payment"}
	}
	return nil
}

// END resolve_checkout

// BEGIN on_event
// OnEvent est appelé une fois par événement VÉRIFIÉ. Il doit être rapide (Wave exige < 5 s) et
// idempotent. Renvoyer une erreur fait répondre 500 : le provider rejouera.
func OnEvent(ctx context.Context, e *pay.Event) error {
	// 1. idempotence : PRIMARY KEY (provider, event_id) → INSERT ... ON CONFLICT DO NOTHING
	inserted, err := insertPaymentEvent(ctx, e)
	if err != nil {
		return err
	}
	if !inserted {
		return nil // doublon déjà traité
	}

	switch e.Type {
	case pay.EventPaymentSucceeded:
		// abonnement ? (référence "sub_<id>_<epoch>_<période>")
		if _, _, _, ok := billing.ParseReference(e.Payment.Reference); ok {
			return ApplySubscriptionPayment(ctx, e)
		}
		// commande : garde TransactionID, c'est la clé des remboursements et litiges futurs
		if err := markOrderPaid(ctx, e.Payment.Reference, e.Payment.TransactionID, e.Payment.PaidAt); err != nil {
			return err
		}
		return SettleSellers(ctx, e)

	case pay.EventPaymentAuthorized:
		// capture manuelle (Adyen) : fonds réservés, RIEN n'est encaissé. Ne livre pas.
		return markOrderStatus(ctx, e.Payment.Reference, pay.StatusAuthorized)

	case pay.EventPaymentFailed:
		// tentative échouée : le client peut réessayer, le statut ne change pas. Informatif.

	case pay.EventPaymentExpired, pay.EventPaymentCanceled:
		return markOrderStatus(ctx, e.Payment.Reference, e.Payment.Status)

	case pay.EventPaymentCaptureFailed:
		alertOps(ctx, "capture failed: do not ship", e) // peut suivre un payment.succeeded

	case pay.EventRefundSucceeded:
		return OnRefund(ctx, e)

	case pay.EventDisputeOpened, pay.EventDisputeWon, pay.EventDisputeLost:
		return OnDispute(ctx, e)
	}
	return nil
}

// END on_event

// BEGIN marketplace_checkout
// StartMarketplaceCheckout : Prepare choisit seul entre split natif et reversement après encaissement.
func StartMarketplaceCheckout(ctx context.Context, router *pay.Router, collect pay.Provider,
	ord marketplace.Order, sellers map[string]marketplace.Seller) (*pay.Checkout, error) {

	plan, err := marketplace.Prepare(ord, sellers, collect, marketplace.Options{Description: "Commande " + ord.Reference})
	if err != nil {
		return nil, err // marketplace.ErrNoSettlement : aucun moyen de payer un vendeur, on n'encaisse pas
	}
	if err := savePlan(ctx, ord.Reference, plan); err != nil {
		return nil, err
	}
	return router.CreateCheckout(ctx, pay.CheckoutRequest{
		Reference:  ord.Reference,
		Amount:     plan.Total,
		SuccessURL: "https://shop.sn/ok",
		CancelURL:  "https://shop.sn/ko",
		Splits:     plan.Splits, // vide en mode ModeAfterCharge ; rempli en mode natif (Stripe, Adyen)
	})
}

// END marketplace_checkout

// BEGIN settle_sellers
// SettleSellers : à payment.succeeded, écrit le grand livre puis, en mode après-encaissement, reverse les vendeurs.
func SettleSellers(ctx context.Context, e *pay.Event) error {
	plan, err := loadPlan(ctx, e.Payment.Reference)
	if err != nil || plan == nil {
		return err
	}
	if err := insertLedger(ctx, marketplace.SaleEntries(e.Payment.Reference, plan.Shares, time.Now())); err != nil {
		return err
	}
	if plan.Mode != marketplace.ModeAfterCharge {
		return nil // split natif : le provider a déjà réparti
	}
	providers := map[string]pay.Provider{} // nom → provider (router.Provider)
	for _, tr := range plan.Transfers {
		if _, ok := providers[tr.Provider]; !ok {
			// providers[tr.Provider], _ = router.Provider(tr.Provider)
		}
	}
	// claim = INSERT INTO payouts (reference, ..., status) VALUES (..., 'reserved') ON CONFLICT DO NOTHING
	// → (true, nil) : tu paies ; (false, nil) : déjà réservé, on saute. C'est ce qui évite le double paiement.
	for _, r := range marketplace.Execute(ctx, plan, providers, claimPayout) {
		req := r.Transfer.Request
		switch {
		case r.Skipped:
		case errors.Is(r.Err, pay.ErrAmbiguous):
			// issue inconnue (PayDunya : timeout/5xx) : NE REJOUE PAS. Marque 'ambiguous', vérifie le tableau de bord.
			_ = setPayoutStatus(ctx, req.Reference, "ambiguous", nil)
		case r.Err != nil:
			_ = setPayoutStatus(ctx, req.Reference, "failed", nil) // refus net : corrige puis rejoue
		case r.Payout.Status == pay.PayoutFailed:
			_ = setPayoutStatus(ctx, req.Reference, "failed", r.Payout)
		default:
			// débite le vendeur dès que le reversement existe (succeeded OU processing)
			entry := marketplace.PayoutEntry(req.Reference, r.Transfer.SellerID, r.Payout.Amount, time.Now())
			if err := insertLedger(ctx, []marketplace.Entry{entry}); err != nil {
				return err
			}
			_ = setPayoutStatus(ctx, req.Reference, string(r.Payout.Status), r.Payout)
		}
	}
	return nil
}

// END settle_sellers

// BEGIN refund_dispute
// OnRefund : retrouve la commande par TransactionID (stocké à payment.succeeded), puis répartit le remboursement.
func OnRefund(ctx context.Context, e *pay.Event) error {
	ref, err := orderRefByTransaction(ctx, e.Provider, e.Payment.TransactionID)
	if err != nil || ref == "" {
		return err
	}
	shares, err := loadShares(ctx, ref)
	if err != nil {
		return err
	}
	// la commission est rendue au prorata (FeeKept / FeeRefunded sont les autres politiques)
	entries, err := marketplace.RefundEntries(ref, e.Refund.ID, shares, e.Refund.Amount, marketplace.FeeRefundedProportionally, time.Now())
	if err != nil {
		return err
	}
	return insertLedger(ctx, entries)
}

// OnDispute : le litige est reporté sur le vendeur tant que tu ne l'as pas gagné.
func OnDispute(ctx context.Context, e *pay.Event) error {
	ref, err := orderRefByTransaction(ctx, e.Provider, e.Payment.TransactionID)
	if err != nil || ref == "" {
		return err
	}
	shares, err := loadShares(ctx, ref)
	if err != nil {
		return err
	}
	d, now, noFee := e.Dispute, time.Now(), pay.Money{} // noFee : mets les frais de litige du provider si tu les répercutes
	var entries []marketplace.Entry
	switch e.Type {
	case pay.EventDisputeOpened:
		if d.FundsWithdrawn { // Adyen CHARGEBACK, Stripe hors "warning_*" : l'argent est déjà parti
			entries, err = marketplace.DisputeEntries(ref, d.ID, shares, d.Amount, noFee, now)
		}
	case pay.EventDisputeWon:
		entries, err = marketplace.DisputeWonEntries(ref, d.ID, shares, d.Amount, noFee, now) // restitue exactement ce qui a été repris
	}
	if err != nil {
		return err
	}
	return insertLedger(ctx, entries)
}

// END refund_dispute

// BEGIN reconcile_cron
// ReconcileCron (toutes les quelques minutes) : Wave n'a AUCUN webhook de reversement, relis les reversements en suspens.
func ReconcileCron(ctx context.Context, providers map[string]pay.Provider) error {
	records, err := listOpenPayouts(ctx) // status IN ('reserved','pending','ambiguous')
	if err != nil {
		return err
	}
	for _, r := range marketplace.ReconcilePayouts(ctx, providers, records) {
		ref := r.Record.Reference
		switch {
		case r.Duplicate:
			fmt.Println("ALERTE : plusieurs reversements pour", ref, ": argent peut-être versé deux fois")
		case r.Verdict == marketplace.VerdictSucceeded, r.Verdict == marketplace.VerdictPending:
			_ = setPayoutStatus(ctx, ref, string(r.Payout.Status), r.Payout)
		case r.Verdict == marketplace.VerdictFailed:
			_ = setPayoutStatus(ctx, ref, "failed", r.Payout)
			// recrédite le vendeur : PayoutReversedEntry(ref, sellerID, amount, now) dans le grand livre
		case r.Verdict == marketplace.VerdictNotFound:
			// le provider ne connaît pas cette référence : sur Wave/Stripe tu peux rejouer le MÊME PayoutRequest
		default: // VerdictUnknown : provider sans relecture (PayDunya) → vérifier à la main
		}
	}
	return nil
}

// END reconcile_cron

// BEGIN weekly_payout
// WeeklyPayout regroupe le solde disponible d'un vendeur en un seul reversement (moins de frais Wave).
func WeeklyPayout(ctx context.Context, p pay.Payouter, sellerID, phone, week string) error {
	entries, err := listLedger(ctx, sellerID)
	if err != nil {
		return err
	}
	now := time.Now()
	// les ventes de moins de 7 jours restent bloquées (remboursements, litiges) ; les débits comptent tout de suite
	avail := marketplace.Available(entries, marketplace.SellerAccount(sellerID), "XOF", now, 7*24*time.Hour)
	req, ok := marketplace.ScheduledPayout(sellerID, phone, week, pay.XOF(avail), pay.XOF(5000))
	if !ok {
		return nil // en dessous du minimum
	}
	po, err := p.Payout(ctx, *req) // Reference "po:<vendeur>:<semaine>" : stable, donc rejouable sur Wave
	if err != nil {
		return err
	}
	if po.Status == pay.PayoutPending { // Wave "processing" : attente bornée, le cron de réconciliation prendra le relais
		po, err = marketplace.WaitForPayout(ctx, p, po.ID, marketplace.WaitOptions{Timeout: 20 * time.Second})
		if err != nil && !errors.Is(err, marketplace.ErrStillPending) {
			return err
		}
	}
	return insertLedger(ctx, []marketplace.Entry{marketplace.PayoutEntry(req.Reference, sellerID, req.Amount, now)})
}

// END weekly_payout

// BEGIN billing_cron
// BillingCron (toutes les heures) : fait avancer les abonnements et exécute les actions.
// Persiste l'état ET les actions dans la même transaction (outbox), puis envoie : un crash ne perd ni ne double une facture.
func BillingCron(ctx context.Context, router *pay.Router, now time.Time) error {
	subs, err := listLiveSubscriptions(ctx) // status NOT IN ('canceled','expired')
	if err != nil {
		return err
	}
	for _, s := range subs {
		next, actions := s.Evaluate(now, billing.DefaultPolicy())
		if err := saveSubscription(ctx, next); err != nil {
			return err
		}
		for _, a := range actions {
			switch a.Type {
			case billing.ActionIssueInvoice, billing.ActionSendReminder:
				co, err := billing.Charge(ctx, router, a.Invoice, billing.ChargeOptions{
					SuccessURL:    "https://app.shop.sn/billing?paid=1",
					CancelURL:     "https://app.shop.sn/billing",
					CustomerEmail: customerEmail(ctx, s.CustomerID),
				})
				if err != nil {
					return err
				}
				_ = sendPaymentLink(ctx, s.CustomerID, a.Invoice.Description, co) // email, SMS, WhatsApp
			case billing.ActionPaidByCredit:
				_ = notifyCustomer(ctx, s.CustomerID, "Période réglée par votre crédit")
			case billing.ActionExpire:
				_ = notifyCustomer(ctx, s.CustomerID, "Abonnement expiré")
			case billing.ActionChangeExpired:
				// la facture de changement de plan n'a pas été payée : expire son lien (pay.Expirer) ; il reste sur son plan
			}
		}
	}
	return nil
}

// END billing_cron

// BEGIN apply_subscription_payment
// ApplySubscriptionPayment : à payment.succeeded dont la référence est "sub_...". Idempotent.
func ApplySubscriptionPayment(ctx context.Context, e *pay.Event) error {
	subID, _, _, ok := billing.ParseReference(e.Payment.Reference)
	if !ok {
		return nil
	}
	sub, err := loadSubscription(ctx, subID)
	if err != nil {
		return err
	}
	next, applied, err := sub.ApplyPayment(e.Payment.Reference, e.Payment.Amount)
	switch {
	case errors.Is(err, billing.ErrExpired):
		// le client a payé APRÈS l'expiration : l'argent est encaissé, ne l'ignore jamais.
		// Soit tu rembourses (pay.Refunder), soit tu le réactives :
		next, err = sub.ApplyLatePayment(time.Now(), e.Payment.Amount)
		applied = err == nil
	case errors.Is(err, billing.ErrNoPendingChange):
		alertOps(ctx, "paiement d'un changement de plan abandonné : rembourser ou refaire le changement", e)
		return nil
	}
	if err != nil {
		return err
	}
	if !applied {
		return nil // webhook rejoué ou ancienne phase : sans effet
	}
	return saveSubscription(ctx, next)
}

// END apply_subscription_payment

// BEGIN change_plan
// ChangePlan : upgrade (immédiat, prorata) ou downgrade (fin de période). Renvoie un lien seulement s'il y a un reste à payer.
func ChangePlan(ctx context.Context, router *pay.Router, subID string, to billing.Plan) (*pay.Checkout, error) {
	sub, err := loadSubscription(ctx, subID)
	if err != nil {
		return nil, err
	}
	next, inv, err := sub.ChangePlan(time.Now(), to, billing.ChangeOptions{}) // Timing: auto
	if err != nil {
		return nil, err // ErrInvoiceOutstanding, ErrChangePending, ErrNotChangeable, ErrSamePlan, ErrCurrencyChange
	}
	if err := saveSubscription(ctx, next); err != nil {
		return nil, err
	}
	if inv == nil {
		return nil, nil // changement programmé, ou appliqué sans paiement (crédit suffisant)
	}
	// l'abonné reste sur son ancien plan jusqu'au paiement de cette facture (ApplyPayment bascule)
	return billing.Charge(ctx, router, *inv, billing.ChargeOptions{
		SuccessURL: "https://app.shop.sn/billing?changed=1", CancelURL: "https://app.shop.sn/billing",
	})
}

// END change_plan
