// Package pay est une couche d'abstraction paiement pour SaaS en Go.
//
// Le cœur ne dépend d'aucun provider ni d'aucune base de données : il définit
// des types normalisés (Money, Payment, Event), de petites interfaces par
// capacité (Provider, Refunder, Expirer...) et un Router avec fallback.
// Les providers vivent dans providers/*. La persistance reste dans ton app.
package pay

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Status est l'état normalisé d'un paiement.
//
//	pending    → authorized | succeeded | expired | failed | canceled
//	authorized → succeeded | canceled | expired      (capture manuelle : fonds réservés, pas encore encaissés)
//	succeeded  → refunded
//	expired | failed | canceled → succeeded          (l'argent reçu l'emporte toujours, cf. CanTransitionTo)
//
// Un échec de tentative (EventPaymentFailed) ne change PAS le statut : chez
// Wave comme chez Stripe le client peut réessayer sur le même checkout. Le
// statut d'échec définitif est expired (ou failed quand le provider l'annonce
// explicitement comme terminal).
type Status string

const (
	StatusPending Status = "pending"
	// StatusAuthorized : le client a payé mais les fonds ne sont que RÉSERVÉS
	// (capture manuelle). Rien n'est encaissé tant que Capturer.Capture n'a pas abouti.
	StatusAuthorized Status = "authorized"
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
	StatusExpired    Status = "expired"
	// StatusCanceled : l'autorisation a été annulée (Voider.Void) avant capture.
	StatusCanceled Status = "canceled"
	StatusRefunded Status = "refunded"
)

// Final indique qu'aucune transition normale ne sort de cet état
// (hors remboursement d'un paiement réussi).
func (s Status) Final() bool { return s != StatusPending && s != StatusAuthorized }

// CanTransitionTo protège contre les webhooks en désordre ou en double
// (les providers garantissent "au moins une fois", pas l'ordre).
//
// Exception voulue : un succès confirmé par le provider est toujours accepté,
// même après failed/expired. Refuser un paiement réellement encaissé (facture
// annulée côté client puis payée quand même, notification en retard...) ferait
// disparaître de l'argent ; mieux vaut le voir et le traiter (remboursement
// ou livraison).
func (s Status) CanTransitionTo(to Status) bool {
	if s == to {
		return false
	}
	switch s {
	case StatusPending:
		return to == StatusAuthorized || to == StatusSucceeded || to == StatusFailed || to == StatusExpired || to == StatusCanceled
	case StatusAuthorized:
		return to == StatusSucceeded || to == StatusCanceled || to == StatusExpired
	case StatusFailed, StatusExpired, StatusCanceled:
		return to == StatusSucceeded
	case StatusSucceeded:
		return to == StatusRefunded
	default:
		return false
	}
}

// CheckoutRequest décrit un paiement à initier.
type CheckoutRequest struct {
	// Reference est l'identifiant de ta commande/facture. Obligatoire : c'est
	// la clé qui relie le paiement provider à ta base.
	Reference   string
	Amount      Money
	Description string // affiché au client quand le provider le supporte

	SuccessURL string // https obligatoire pour Wave
	CancelURL  string // "error_url" chez Wave

	CustomerEmail string
	// RestrictToPhone (E.164, ex. +221771234567) limite le paiement à ce
	// numéro quand le provider le supporte (Wave: restrict_payer_mobile).
	RestrictToPhone string

	// Metadata est transmise aux providers qui la supportent (Stripe).
	// Wave l'ignore : retrouve ta commande via Reference.
	Metadata map[string]string

	// IdempotencyKey évite les doublons sur retry (Stripe). Wave ne documente
	// pas d'en-tête d'idempotence : déduplique via Reference.
	IdempotencyKey string

	// Splits répartit le paiement entre vendeurs et plateforme PENDANT
	// l'encaissement. Réservé aux providers NativeSplitter ; sinon ErrUnsupported
	// (jamais ignoré en silence). Voir package marketplace pour choisir le mode.
	Splits []Split
}

// Validate vérifie les champs communs à tous les providers.
func (r CheckoutRequest) Validate() error {
	switch {
	case r.Reference == "":
		return errors.New("pay: Reference is required")
	case len(r.Reference) > 255:
		return errors.New("pay: Reference must be at most 255 characters")
	case !r.Amount.IsPositive():
		return errors.New("pay: Amount must be positive")
	case r.Amount.Currency == "":
		return errors.New("pay: Amount.Currency is required")
	case r.SuccessURL == "" || r.CancelURL == "":
		return errors.New("pay: SuccessURL and CancelURL are required")
	}
	return ValidateSplits(r.Amount, r.Splits)
}

// Checkout est la session de paiement créée : redirige le client vers URL.
type Checkout struct {
	Provider  string    `json:"provider"`
	ID        string    `json:"id"` // id de session côté provider (à stocker)
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"` // zéro si inconnu
}

// Payment est l'état normalisé d'un paiement côté provider.
//
// TransactionID est la clé qui relie les événements de remboursement et de
// litige au paiement d'origine : Adyen = PSP reference, Stripe = PaymentIntent,
// Wave = transaction_id. Stocke-la quand tu reçois payment.succeeded.
type Payment struct {
	Provider       string    `json:"provider"`
	ID             string    `json:"id"`                  // id de session/checkout côté provider
	Reference      string    `json:"reference,omitempty"` // CheckoutRequest.Reference ; peut être vide dans certains webhooks
	Amount         Money     `json:"amount,omitzero"`     // zéro si le provider ne l'a pas fourni
	Status         Status    `json:"status"`
	FailureCode    string    `json:"failureCode,omitempty"` // dernière tentative échouée, si connue
	FailureMessage string    `json:"failureMessage,omitempty"`
	TransactionID  string    `json:"transactionId,omitempty"`
	CreatedAt      time.Time `json:"createdAt,omitzero"`
	PaidAt         time.Time `json:"paidAt,omitzero"`
}

// EventType est le type normalisé d'un webhook.
type EventType string

const (
	EventPaymentSucceeded EventType = "payment.succeeded"
	// EventPaymentFailed signale une TENTATIVE échouée ; le checkout reste
	// ouvert et le statut reste pending (voir Status).
	EventPaymentFailed  EventType = "payment.failed"
	EventPaymentExpired EventType = "payment.expired"

	// Capture manuelle (Adyen) : le client a payé, les fonds sont réservés.
	// Livre/active seulement après payment.succeeded (capture réussie).
	EventPaymentAuthorized EventType = "payment.authorized"
	// EventPaymentCanceled : autorisation annulée avant capture.
	EventPaymentCanceled EventType = "payment.canceled"
	// EventPaymentCaptureFailed : la capture a échoué, y compris APRÈS un
	// payment.succeeded. L'argent n'est pas (ou plus) encaissé : alerte, ne livre pas.
	// Le statut ne bouge pas ; Payment.FailureCode = "capture_failed".
	EventPaymentCaptureFailed EventType = "payment.capture_failed"

	// Remboursements : Event.Refund est renseigné, Event.Payment.TransactionID
	// désigne le paiement d'origine. Compare Refund.Amount au montant du paiement
	// pour distinguer total et partiel.
	EventRefundSucceeded EventType = "refund.succeeded"
	EventRefundFailed    EventType = "refund.failed"

	// Litiges (chargebacks) : Event.Dispute est renseigné.
	EventDisputeOpened EventType = "dispute.opened"
	EventDisputeWon    EventType = "dispute.won"
	EventDisputeLost   EventType = "dispute.lost"
)

// Refund décrit un remboursement.
type Refund struct {
	ID     string
	Amount Money
	Reason string // motif du provider, si connu
}

// DisputeStatus est l'état normalisé d'un litige.
type DisputeStatus string

const (
	DisputeOpen DisputeStatus = "open"
	DisputeWon  DisputeStatus = "won"
	DisputeLost DisputeStatus = "lost"
)

// Dispute décrit un litige / chargeback.
type Dispute struct {
	ID     string
	Amount Money
	Reason string
	Status DisputeStatus
	// FundsWithdrawn : le provider a déjà débité le montant de ton solde
	// (Adyen CHARGEBACK ; Stripe à l'ouverture). À reprendre au vendeur dans ton grand livre.
	FundsWithdrawn bool
	RespondBy      time.Time // date limite pour contester, zéro si inconnue
}

// Event est un webhook vérifié et normalisé.
type Event struct {
	ID       string // unique par provider : clé d'idempotence côté app
	Provider string
	Type     EventType
	Payment  Payment
	Refund   *Refund         // événements refund.*
	Dispute  *Dispute        // événements dispute.*
	Raw      json.RawMessage // payload brut, à archiver (jsonb)
}

// Erreurs sentinelles, à tester avec errors.Is.
var (
	ErrUnsupported      = errors.New("pay: operation not supported by this provider")
	ErrInvalidSignature = errors.New("pay: invalid webhook signature")
	ErrIgnoredEvent     = errors.New("pay: webhook event ignored")
	ErrNotFound         = errors.New("pay: not found")
	ErrNoProvider       = errors.New("pay: no provider matches this request")
	// ErrTemporary : échec transitoire pendant le traitement d'un webhook
	// (ex. re-vérification auprès du provider impossible). WebhookHandler
	// répond 503 pour que le provider rejoue s'il le supporte.
	ErrTemporary = errors.New("pay: temporary failure")
)

// Error est l'erreur normalisée renvoyée par les providers.
type Error struct {
	Provider   string
	Code       string // code provider (ex. "request-validation-error")
	Message    string
	HTTPStatus int
	// Retryable : l'opération peut être retentée ou basculer sur un autre
	// provider (réseau, 429, 5xx). Jamais vrai pour une erreur de validation.
	Retryable bool
	Err       error
}

func (e *Error) Error() string {
	s := "pay: " + e.Provider
	if e.HTTPStatus != 0 {
		s += fmt.Sprintf(" (HTTP %d)", e.HTTPStatus)
	}
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }
