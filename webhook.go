package pay

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// WebhookHandler est un http.Handler générique pour tous les providers.
//
//	mux.Handle("POST /webhooks/{provider}", &pay.WebhookHandler{
//	    Resolve: func(r *http.Request) (pay.Provider, error) {
//	        return router.Provider(r.PathValue("provider"))
//	    },
//	    OnEvent: svc.HandlePaymentEvent,
//	})
//
// Codes renvoyés : 401 signature invalide, 200 événement ignoré ou traité,
// 503 échec transitoire (ErrTemporary), 500 si OnEvent échoue (le provider
// rejouera le webhook s'il le supporte).
//
// OnEvent doit être rapide (Wave attend une réponse en moins de 5 s) et
// idempotent : insère Event.ID dans une table avec clé unique (provider, id)
// et ignore silencieusement les doublons.
type WebhookHandler struct {
	Resolve func(r *http.Request) (Provider, error)
	OnEvent func(ctx context.Context, e *Event) error
	// MaxBody limite la taille du corps lu (défaut 1 Mio).
	MaxBody int64
	Logger  *slog.Logger
}

func (h *WebhookHandler) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := h.MaxBody
	if limit <= 0 {
		limit = 1 << 20
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusRequestEntityTooLarge)
		return
	}

	p, err := h.Resolve(r)
	if err != nil {
		h.logger().Warn("webhook: unknown provider", "err", err)
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}

	var events []*Event
	if bp, ok := p.(BatchParser); ok {
		events, err = bp.ParseWebhookBatch(body, r.Header)
	} else {
		var ev *Event
		if ev, err = p.ParseWebhook(body, r.Header); err == nil {
			events = []*Event{ev}
		}
	}
	switch {
	case errors.Is(err, ErrInvalidSignature):
		h.logger().Warn("webhook: invalid signature", "provider", p.Name())
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	case errors.Is(err, ErrIgnoredEvent):
		h.ack(w, p)
		return
	case errors.Is(err, ErrTemporary):
		h.logger().Warn("webhook: temporary failure", "provider", p.Name(), "err", err)
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		return
	case err != nil:
		h.logger().Warn("webhook: bad payload", "provider", p.Name(), "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	for _, ev := range events {
		if err := h.OnEvent(r.Context(), ev); err != nil {
			h.logger().Error("webhook: handler failed", "provider", p.Name(), "event", ev.ID, "err", err)
			http.Error(w, "handler error", http.StatusInternalServerError)
			return
		}
	}
	h.ack(w, p)
}

// ack répond 200, avec le corps imposé par le provider s'il en a un.
func (h *WebhookHandler) ack(w http.ResponseWriter, p Provider) {
	w.WriteHeader(http.StatusOK)
	if wr, ok := p.(WebhookResponder); ok {
		_, _ = w.Write(wr.WebhookAck())
	}
}
