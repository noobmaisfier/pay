package pay

import (
	"context"
	"errors"
	"time"
)

// PayoutStatus est l'état normalisé d'un reversement.
type PayoutStatus string

const (
	PayoutPending   PayoutStatus = "pending"
	PayoutSucceeded PayoutStatus = "succeeded"
	PayoutFailed    PayoutStatus = "failed"
	PayoutReversed  PayoutStatus = "reversed"
)

// Recipient est le bénéficiaire d'un reversement.
type Recipient struct {
	// Account : numéro mobile E.164 (Wave), alias de compte PayDunya (email ou
	// numéro), ou identifiant de compte connecté (Stripe : acct_...).
	Account string `json:"account"`
	Name    string `json:"name,omitempty"` // vérification côté provider quand supporté
}

// PayoutRequest décrit un reversement.
type PayoutRequest struct {
	// Reference identifie CE reversement de façon unique et stable. Elle sert de
	// clé d'idempotence quand le provider en a une (Wave, Stripe) : rejouer la
	// même requête ne paie pas deux fois. Génère-la AVANT l'appel et stocke-la.
	Reference   string
	Amount      Money
	Recipient   Recipient
	Description string // ≤ 40 caractères pour Wave
	Metadata    map[string]string
}

// Validate vérifie les champs communs à tous les providers.
func (r PayoutRequest) Validate() error {
	switch {
	case r.Reference == "":
		return errors.New("pay: payout Reference is required")
	case !r.Amount.IsPositive() || r.Amount.Currency == "":
		return errors.New("pay: payout Amount must be positive with a currency")
	case r.Recipient.Account == "":
		return errors.New("pay: payout Recipient.Account is required")
	}
	return nil
}

// Payout est l'état normalisé d'un reversement côté provider.
type Payout struct {
	Provider       string       `json:"provider"`
	ID             string       `json:"id"`
	Reference      string       `json:"reference,omitempty"`
	Amount         Money        `json:"amount"`
	Fee            Money        `json:"fee,omitzero"` // frais prélevés en plus, si le provider les donne
	Status         PayoutStatus `json:"status"`
	FailureCode    string       `json:"failureCode,omitempty"`
	FailureMessage string       `json:"failureMessage,omitempty"`
	CreatedAt      time.Time    `json:"createdAt,omitzero"`
}

// Payouter verse de l'argent à un tiers APRÈS encaissement (Wave Payout,
// PayDunya PER, transferts Stripe Connect).
type Payouter interface {
	Payout(ctx context.Context, req PayoutRequest) (*Payout, error)
	GetPayout(ctx context.Context, id string) (*Payout, error)
}

// ErrAmbiguous : l'issue d'un appel qui déplace de l'argent est inconnue
// (timeout ou erreur 5xx après envoi) sur un provider SANS clé d'idempotence.
// Ne rejoue PAS automatiquement : vérifie d'abord dans le tableau de bord du
// provider, puis marque le reversement manuellement.
var ErrAmbiguous = errors.New("pay: outcome unknown, do not retry blindly")
