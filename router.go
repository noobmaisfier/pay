package pay

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// Rule associe une condition à une liste ordonnée de providers (fallback).
type Rule struct {
	Match     func(CheckoutRequest) bool
	Providers []string
}

// Router choisit le provider selon des règles et bascule sur le suivant en cas
// d'erreur retryable (réseau, 429, 5xx). Les règles sont évaluées dans l'ordre :
// la première qui matche gagne.
//
// Multi-tenant : crée un Router par tenant (avec les credentials du marchand)
// et garde-le en cache côté app.
type Router struct {
	mu        sync.RWMutex
	providers map[string]Provider
	rules     []Rule
}

// NewRouter enregistre les providers disponibles.
func NewRouter(providers ...Provider) *Router {
	r := &Router{providers: make(map[string]Provider, len(providers))}
	for _, p := range providers {
		r.providers[p.Name()] = p
	}
	return r
}

// Provider renvoie un provider par nom (pour GetPayment, ParseWebhook, Refund...).
func (r *Router) Provider(name string) (Provider, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	if !ok {
		return nil, fmt.Errorf("pay: unknown provider %q", name)
	}
	return p, nil
}

// Route ajoute une règle. Les noms de providers sont essayés dans l'ordre.
func (r *Router) Route(match func(CheckoutRequest) bool, providers ...string) *Router {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rules = append(r.rules, Rule{Match: match, Providers: providers})
	return r
}

// Default ajoute une règle qui matche toujours (à mettre en dernier).
func (r *Router) Default(providers ...string) *Router {
	return r.Route(func(CheckoutRequest) bool { return true }, providers...)
}

// Currency matche une ou plusieurs devises.
func Currency(codes ...string) func(CheckoutRequest) bool {
	set := make(map[string]bool, len(codes))
	for _, c := range codes {
		set[New(0, c).Currency] = true
	}
	return func(r CheckoutRequest) bool { return set[r.Amount.Currency] }
}

// CreateCheckout choisit le provider et crée le checkout.
// Erreurs : ErrNoProvider si aucune règle ne matche ; sinon la dernière erreur.
func (r *Router) CreateCheckout(ctx context.Context, req CheckoutRequest) (*Checkout, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, rule := range r.rules {
		if !rule.Match(req) {
			continue
		}
		var last error
		for _, name := range rule.Providers {
			p, ok := r.providers[name]
			if !ok {
				last = fmt.Errorf("pay: unknown provider %q in rule", name)
				continue
			}
			if len(req.Splits) > 0 {
				ns, ok := p.(NativeSplitter)
				if !ok || !ns.CanSplit(req.Splits) {
					last = fmt.Errorf("%w: provider %q cannot split this payment at charge time", ErrUnsupported, name)
					continue
				}
			}
			co, err := p.CreateCheckout(ctx, req)
			if err == nil {
				return co, nil
			}
			last = err
			var pe *Error
			if !errors.As(err, &pe) || !pe.Retryable || ctx.Err() != nil {
				return nil, err // erreur non retryable : ne pas masquer par un fallback
			}
		}
		if last != nil {
			return nil, last
		}
	}
	return nil, ErrNoProvider
}
