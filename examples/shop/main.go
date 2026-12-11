// Exemple d'intégration minimal (stdlib uniquement, stockage en mémoire).
// En vrai, remplace `store` par tes requêtes qlx dans ton service (voir migrations/001_payments.sql).
//
//	WAVE_API_KEY=... WAVE_WEBHOOK_SECRET=... BASE_URL=https://shop.example go run ./examples/shop
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/providers/wave"
)

type order struct {
	Status     pay.Status `json:"status"`
	Provider   string     `json:"provider"`
	PaymentID  string     `json:"payment_id"`
	CheckoutID string     `json:"-"`
}

type store struct {
	mu     sync.Mutex
	orders map[string]*order // clé = Reference
	seen   map[string]bool   // "provider:eventID" (en prod : PRIMARY KEY de payment_events)
}

func (s *store) apply(_ context.Context, e *pay.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := e.Provider + ":" + e.ID
	if s.seen[key] {
		return nil // doublon : on répond 200 sans retraiter
	}
	s.seen[key] = true

	// Wave n'envoie pas toujours la référence (payment.failed) : en prod, retrouve
	// la commande via (provider, provider_payment_id) plutôt que via Reference.
	o := s.orders[e.Payment.Reference]
	if o == nil {
		return nil
	}
	if o.Status.CanTransitionTo(e.Payment.Status) {
		o.Status = e.Payment.Status
	}
	return nil
}

func main() {
	waveClient, err := wave.New(wave.Config{
		APIKey:        os.Getenv("WAVE_API_KEY"),
		SigningSecret: os.Getenv("WAVE_SIGNING_SECRET"), // optionnel
		WebhookSecret: os.Getenv("WAVE_WEBHOOK_SECRET"),
	})
	if err != nil {
		log.Fatal(err)
	}
	router := pay.NewRouter(waveClient).Default("wave") // ajoute stripe ici pour les cartes
	base := os.Getenv("BASE_URL")

	st := &store{orders: map[string]*order{}, seen: map[string]bool{}}
	mux := http.NewServeMux()

	mux.HandleFunc("POST /orders/{ref}/pay", func(w http.ResponseWriter, r *http.Request) {
		ref := r.PathValue("ref")
		co, err := router.CreateCheckout(r.Context(), pay.CheckoutRequest{
			Reference:  ref,
			Amount:     pay.XOF(5000),
			SuccessURL: base + "/orders/" + ref + "?paid=1",
			CancelURL:  base + "/orders/" + ref + "?error=1",
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		st.mu.Lock()
		st.orders[ref] = &order{Status: pay.StatusPending, Provider: co.Provider, PaymentID: co.ID}
		st.mu.Unlock()
		http.Redirect(w, r, co.URL, http.StatusSeeOther) // dans le navigateur, jamais en webview
	})

	mux.HandleFunc("GET /orders/{ref}", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		o := st.orders[r.PathValue("ref")]
		st.mu.Unlock()
		if o == nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(o) // la redirection success_url ne prouve PAS le paiement : seul le webhook compte
	})

	mux.Handle("POST /webhooks/{provider}", &pay.WebhookHandler{
		Resolve: func(r *http.Request) (pay.Provider, error) { return router.Provider(r.PathValue("provider")) },
		OnEvent: st.apply,
	})

	log.Fatal(http.ListenAndServe(":8080", mux))
}
