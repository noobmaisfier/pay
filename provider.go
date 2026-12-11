package pay

import (
	"context"
	"net/http"
)

// Provider est le contrat minimal que tout provider doit remplir.
type Provider interface {
	Name() string
	CreateCheckout(ctx context.Context, req CheckoutRequest) (*Checkout, error)
	GetPayment(ctx context.Context, id string) (*Payment, error)
	// ParseWebhook vérifie l'authenticité (signature) puis normalise l'événement.
	// body doit être le corps BRUT, non re-sérialisé.
	// Renvoie ErrInvalidSignature, ErrIgnoredEvent ou une erreur de parsing.
	ParseWebhook(body []byte, header http.Header) (*Event, error)
}

// Capacités optionnelles : détecte-les par assertion de type.
//
//	if rf, ok := p.(pay.Refunder); ok { ... }

// Refunder rembourse un paiement. amount nil = remboursement total.
// Un provider qui ne sait rembourser qu'en total renvoie ErrUnsupported
// quand amount != nil.
type Refunder interface {
	Refund(ctx context.Context, paymentID string, amount *Money) error
}

// Expirer clôture un checkout ouvert pour empêcher tout paiement ultérieur.
type Expirer interface {
	Expire(ctx context.Context, paymentID string) error
}

// ReferenceFinder retrouve des paiements via CheckoutRequest.Reference :
// utile pour dédupliquer avant de recréer un checkout et pour réconcilier.
type ReferenceFinder interface {
	FindByReference(ctx context.Context, reference string) ([]Payment, error)
}

// BatchParser est implémenté par les providers dont une seule requête webhook
// peut contenir plusieurs événements (Adyen : notificationItems). Si le
// provider l'implémente, WebhookHandler l'utilise à la place de ParseWebhook
// et appelle OnEvent pour chaque événement, dans l'ordre. Une liste vide
// équivaut à ErrIgnoredEvent.
type BatchParser interface {
	ParseWebhookBatch(body []byte, header http.Header) ([]*Event, error)
}

// WebhookResponder permet à un provider d'imposer le corps de sa réponse de
// succès. Adyen exige "[accepted]" sur chaque notification, y compris celles
// qu'on ignore, sinon il rejoue puis finit par désactiver le webhook.
type WebhookResponder interface {
	WebhookAck() []byte
}

// CaptureRequest demande l'encaissement d'un paiement autorisé.
type CaptureRequest struct {
	// PaymentID : référence du paiement chez le provider (Adyen : PSP reference,
	// = Payment.TransactionID de l'événement payment.authorized).
	PaymentID string
	// Amount : montant à encaisser, inférieur ou égal au montant autorisé.
	// Obligatoire : un montant implicite ferait capturer le mauvais total.
	Amount Money
	// Reference identifie CETTE capture : clé d'idempotence et référence côté provider.
	// Une même Reference rejouée ne capture pas deux fois.
	Reference string
}

// Capturer encaisse un paiement autorisé (capture manuelle). L'opération est
// asynchrone : le résultat arrive par webhook (payment.succeeded ou
// payment.capture_failed). Attention, chez Adyen une capture partielle annule
// le reste de l'autorisation, sauf configuration des captures partielles multiples.
type Capturer interface {
	Capture(ctx context.Context, req CaptureRequest) error
}

// Voider annule une autorisation non capturée (libère les fonds du client).
// reference sert d'idempotence et de référence côté provider.
type Voider interface {
	Void(ctx context.Context, paymentID, reference string) error
}

// PayoutFinder retrouve des reversements par leur Reference : indispensable
// pour réconcilier un reversement dont l'issue est inconnue (processing,
// timeout) quand on n'a pas l'id du provider, et pour détecter un doublon.
type PayoutFinder interface {
	FindPayoutByReference(ctx context.Context, reference string) ([]Payout, error)
}
