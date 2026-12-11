// Package payhttp expose deux handlers net/http, prêts à monter, que le client
// TypeScript (client-ts/) sait appeler : créer un checkout et relire un paiement.
//
//	mux.Handle("POST /api/pay/checkouts", payhttp.CheckoutHandler(router, resolve))
//	mux.Handle("GET /api/pay/payments/{provider}/{id}", payhttp.PaymentHandler(router, authorize))
//
// Règle de sécurité centrale : le navigateur n'envoie JAMAIS un prix. Il envoie
// une intention opaque ({"orderId": "..."}) ; ton CheckoutResolver relit la
// commande dans ta base, vérifie que l'utilisateur en est propriétaire et
// décide du montant. De même, PaymentHandler exige un Authorize : sans lui,
// n'importe qui pourrait lire n'importe quel paiement en devinant un id.
package payhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/noobmaisfier/pay"
)

// Error est une erreur que ton code renvoie volontairement au client.
// Toute autre erreur est traduite sans fuite d'informations internes.
type Error struct {
	Status  int    // code HTTP (400, 401, 403, 404, 409, 422...)
	Code    string // code stable pour le client (ex. "order_already_paid")
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// CheckoutResolver transforme l'intention du client en requête de paiement.
// body est le JSON brut envoyé par le client. Authentifie l'utilisateur ici
// (cookie, JWT...) et renvoie *Error pour refuser.
type CheckoutResolver func(ctx context.Context, r *http.Request, body json.RawMessage) (pay.CheckoutRequest, error)

// Creator est satisfait par *pay.Router.
type Creator interface {
	CreateCheckout(ctx context.Context, req pay.CheckoutRequest) (*pay.Checkout, error)
}

// Lookup est satisfait par *pay.Router.
type Lookup interface {
	Provider(name string) (pay.Provider, error)
}

// Authorize vérifie que l'appelant a le droit de lire ce paiement.
type Authorize func(ctx context.Context, r *http.Request, provider, paymentID string) error

// Options communes aux handlers.
type Options struct {
	Logger  *slog.Logger
	MaxBody int64 // défaut 64 Kio
}

func (o Options) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	var b errorBody
	b.Error.Code, b.Error.Message = code, msg
	writeJSON(w, status, b)
}

// fail traduit une erreur en réponse. Les détails provider ne sortent jamais
// (messages internes, clés...) : ils sont loggés, le client reçoit un code stable.
func (o Options) fail(w http.ResponseWriter, err error) {
	var he *Error
	var pe *pay.Error
	switch {
	case errors.As(err, &he):
		writeError(w, he.Status, he.Code, he.Message)
	case errors.Is(err, pay.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "payment not found")
	case errors.Is(err, pay.ErrNoProvider), errors.Is(err, pay.ErrUnsupported):
		writeError(w, http.StatusUnprocessableEntity, "unsupported", "no payment method available for this request")
	case errors.As(err, &pe) && pe.Retryable:
		o.logger().Warn("payhttp: provider unavailable", "provider", pe.Provider, "err", err)
		writeError(w, http.StatusServiceUnavailable, "provider_unavailable", "payment provider temporarily unavailable, retry shortly")
	case errors.As(err, &pe):
		o.logger().Warn("payhttp: provider rejected request", "provider", pe.Provider, "code", pe.Code, "err", err)
		writeError(w, http.StatusUnprocessableEntity, "provider_error", "the payment provider rejected this request")
	default:
		o.logger().Error("payhttp: internal error", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

// CheckoutHandler : POST → 201 + pay.Checkout en JSON.
func CheckoutHandler(c Creator, resolve CheckoutResolver, opts ...Options) http.Handler {
	if c == nil || resolve == nil {
		panic("payhttp: CheckoutHandler needs a Creator and a CheckoutResolver")
	}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	limit := o.MaxBody
	if limit <= 0 {
		limit = 64 << 10
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body too large")
			return
		}
		if len(body) == 0 {
			body = []byte("{}")
		}
		if !json.Valid(body) {
			writeError(w, http.StatusBadRequest, "invalid_json", "body must be valid JSON")
			return
		}
		req, err := resolve(r.Context(), r, body)
		if err != nil {
			o.fail(w, err)
			return
		}
		co, err := c.CreateCheckout(r.Context(), req)
		if err != nil {
			o.fail(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, co)
	})
}

// PaymentHandler : GET → 200 + pay.Payment en JSON. Le mux doit déclarer
// {provider} et {id} dans le motif.
func PaymentHandler(l Lookup, authorize Authorize, opts ...Options) http.Handler {
	if l == nil || authorize == nil {
		panic("payhttp: PaymentHandler needs a Lookup and an Authorize function (reading payments without authorization is an IDOR)")
	}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
			return
		}
		provider, id := r.PathValue("provider"), r.PathValue("id")
		if provider == "" || id == "" {
			writeError(w, http.StatusBadRequest, "invalid_path", "provider and id are required")
			return
		}
		// autoriser AVANT tout appel provider : un refus ne doit rien révéler ni rien coûter
		if err := authorize(r.Context(), r, provider, id); err != nil {
			o.fail(w, err)
			return
		}
		p, err := l.Provider(provider)
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "payment not found")
			return
		}
		pm, err := p.GetPayment(r.Context(), id)
		if err != nil {
			o.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, pm)
	})
}
