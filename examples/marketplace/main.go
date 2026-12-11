// Exemple marketplace (stdlib uniquement, stockage en mémoire) : encaisse via Wave,
// reverse les vendeurs APRÈS encaissement, tient le grand livre, gère remboursements et
// litiges. En vrai, remplace `app` par tes requêtes qlx (voir migrations/002_*.sql).
//
//	WAVE_API_KEY=... WAVE_WEBHOOK_SECRET=... BASE_URL=https://shop.example go run ./examples/marketplace
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/marketplace"
	"github.com/noobmaisfier/pay/payhttp"
	"github.com/noobmaisfier/pay/providers/wave"
)

type app struct {
	mu      sync.Mutex
	router  *pay.Router
	sellers map[string]marketplace.Seller
	orders  map[string]marketplace.Order // commandes connues du serveur : le client n'envoie jamais de prix
	plans   map[string]*marketplace.Plan // plan de règlement par commande
	shares  map[string][]marketplace.Share
	ledger  map[string]marketplace.Entry // clé = Entry.Key (UNIQUE en base)
	claimed map[string]bool              // = table payouts (clé primaire reference)
	seen    map[string]bool              // = table payment_events (provider, event_id)
}

func (a *app) record(es []marketplace.Entry) {
	for _, e := range es {
		if _, dup := a.ledger[e.Key]; !dup { // INSERT ... ON CONFLICT DO NOTHING
			a.ledger[e.Key] = e
		}
	}
}

// claim réserve la Reference d'un reversement AVANT de payer (idempotence).
func (a *app) claim(_ context.Context, ref string) (bool, error) {
	if a.claimed[ref] {
		return false, nil
	}
	a.claimed[ref] = true
	return true, nil
}

// onEvent : appelé par WebhookHandler, une fois par événement vérifié.
func (a *app) onEvent(ctx context.Context, e *pay.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if k := e.Provider + ":" + e.ID; a.seen[k] {
		return nil
	} else {
		a.seen[k] = true
	}
	orderRef := e.Payment.Reference
	now := time.Now()

	switch e.Type {
	case pay.EventPaymentSucceeded:
		plan, ok := a.plans[orderRef]
		if !ok {
			return nil
		}
		a.record(marketplace.SaleEntries(orderRef, plan.Shares, now))
		if plan.Mode == marketplace.ModeAfterCharge {
			provs := map[string]pay.Provider{}
			for _, tr := range plan.Transfers {
				p, _ := a.router.Provider(tr.Provider)
				provs[tr.Provider] = p
			}
			for _, r := range marketplace.Execute(ctx, plan, provs, a.claim) {
				switch {
				case r.Skipped:
				case r.Err != nil: // pay.ErrAmbiguous : ne pas rejouer, vérifier chez le provider
					log.Printf("payout %s failed: %v", r.Transfer.Request.Reference, r.Err)
				case r.Payout.Status == pay.PayoutFailed:
					log.Printf("payout %s refused: %s", r.Transfer.Request.Reference, r.Payout.FailureCode)
				default:
					// débite le vendeur dès que le reversement existe (succeeded OU processing) pour
					// ne pas le payer deux fois. Wave n'a pas de webhook de reversement : un "processing"
					// se règle plus tard avec marketplace.ReconcilePayouts (cron).
					a.record([]marketplace.Entry{marketplace.PayoutEntry(r.Transfer.Request.Reference, r.Transfer.SellerID, r.Payout.Amount, now)})
				}
			}
		}
	case pay.EventRefundSucceeded:
		// retrouve la commande via Payment.TransactionID dans ta table payments
		if es, err := marketplace.RefundEntries(orderRef, e.Refund.ID, a.shares[orderRef], e.Refund.Amount, marketplace.FeeRefundedProportionally, now); err == nil {
			a.record(es)
		}
	case pay.EventDisputeOpened:
		if e.Dispute.FundsWithdrawn {
			if es, err := marketplace.DisputeEntries(orderRef, e.Dispute.ID, a.shares[orderRef], e.Dispute.Amount, pay.Money{}, now); err == nil {
				a.record(es)
			}
		}
	case pay.EventDisputeWon:
		if es, err := marketplace.DisputeWonEntries(orderRef, e.Dispute.ID, a.shares[orderRef], e.Dispute.Amount, pay.Money{}, now); err == nil {
			a.record(es)
		}
	}
	return nil
}

func main() {
	waveClient, err := wave.New(wave.Config{
		APIKey:        os.Getenv("WAVE_API_KEY"),
		WebhookSecret: os.Getenv("WAVE_WEBHOOK_SECRET"),
	})
	if err != nil {
		log.Fatal(err)
	}
	a := &app{
		router: pay.NewRouter(waveClient).Default("wave"),
		sellers: map[string]marketplace.Seller{
			"s1": {ID: "s1", Rule: marketplace.Rule{Rate: 1000}, Accounts: map[string]string{"wave": "+221770000001"}},
			"s2": {ID: "s2", Rule: marketplace.Rule{Rate: 800, Fixed: 100}, Accounts: map[string]string{"wave": "+221770000002"}},
		},
		orders: map[string]marketplace.Order{"42": {Reference: "order-42", Lines: []marketplace.Line{
			{SellerID: "s1", Amount: pay.XOF(8000)}, {SellerID: "s2", Amount: pay.XOF(4000)},
		}}},
		plans: map[string]*marketplace.Plan{}, shares: map[string][]marketplace.Share{},
		ledger: map[string]marketplace.Entry{}, claimed: map[string]bool{}, seen: map[string]bool{},
	}
	base := os.Getenv("BASE_URL")
	mux := http.NewServeMux()

	// Le navigateur envoie {"orderId":"42"} ; le montant et les parts viennent d'ici.
	mux.Handle("POST /api/pay/checkouts", payhttp.CheckoutHandler(a.router,
		func(_ context.Context, r *http.Request, body json.RawMessage) (pay.CheckoutRequest, error) {
			if r.Header.Get("X-User") == "" { // remplace par ta vraie authentification
				return pay.CheckoutRequest{}, &payhttp.Error{Status: 401, Code: "unauthenticated", Message: "sign in first"}
			}
			var in struct {
				OrderID string `json:"orderId"`
			}
			_ = json.Unmarshal(body, &in)
			a.mu.Lock()
			defer a.mu.Unlock()
			order, ok := a.orders[in.OrderID]
			if !ok {
				return pay.CheckoutRequest{}, &payhttp.Error{Status: 404, Code: "order_not_found", Message: "unknown order"}
			}
			plan, err := marketplace.Prepare(order, a.sellers, waveClient, marketplace.Options{Description: "Commande " + order.Reference})
			if err != nil {
				return pay.CheckoutRequest{}, err
			}
			a.plans[order.Reference], a.shares[order.Reference] = plan, plan.Shares
			return pay.CheckoutRequest{
				Reference: order.Reference, Amount: plan.Total,
				SuccessURL: base + "/orders/" + in.OrderID + "?paid=1", CancelURL: base + "/orders/" + in.OrderID,
				Splits: plan.Splits, // vide ici : Wave reverse après encaissement
			}, nil
		}))

	mux.Handle("POST /webhooks/{provider}", &pay.WebhookHandler{
		Resolve: func(r *http.Request) (pay.Provider, error) { return a.router.Provider(r.PathValue("provider")) },
		OnEvent: a.onEvent,
	})
	log.Fatal(http.ListenAndServe(":8080", mux))
}
