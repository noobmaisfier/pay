package pay

import (
	"errors"
	"fmt"
)

// SplitRole identifie le bénéficiaire d'une part d'un paiement.
type SplitRole string

const (
	SplitSeller   SplitRole = "seller"
	SplitPlatform SplitRole = "platform" // ta commission
)

// Split est une part d'un paiement. Les parts doivent totaliser exactement le
// montant du checkout.
type Split struct {
	Role SplitRole `json:"role"`
	// Account : identifiant du bénéficiaire CHEZ LE PROVIDER (Stripe : acct_...,
	// Adyen : balance account id). Vide pour la part de la plateforme.
	Account string `json:"account,omitempty"`
	Amount  Money  `json:"amount"`
	// Reference est répétée au provider quand il le supporte (ligne de commande, vendeur...).
	Reference string `json:"reference,omitempty"`
}

// ValidateSplits vérifie la cohérence des parts avec le montant total.
func ValidateSplits(total Money, splits []Split) error {
	if len(splits) == 0 {
		return nil
	}
	var sum int64
	platform := 0
	for i, s := range splits {
		switch s.Role {
		case SplitSeller:
			if s.Account == "" {
				return fmt.Errorf("pay: split %d: seller split needs an Account", i)
			}
		case SplitPlatform:
			platform++
		default:
			return fmt.Errorf("pay: split %d: unknown role %q", i, s.Role)
		}
		if !s.Amount.IsPositive() {
			return fmt.Errorf("pay: split %d: amount must be positive", i)
		}
		if s.Amount.Currency != total.Currency {
			return fmt.Errorf("pay: split %d: currency %s differs from checkout currency %s", i, s.Amount.Currency, total.Currency)
		}
		sum += s.Amount.Amount
	}
	if platform > 1 {
		return errors.New("pay: at most one platform split")
	}
	if sum != total.Amount {
		return fmt.Errorf("pay: splits total %d, checkout amount is %d", sum, total.Amount)
	}
	return nil
}

// NativeSplitter est implémenté par les providers qui savent répartir le
// paiement entre plusieurs bénéficiaires PENDANT l'encaissement (Stripe
// Connect, Adyen for Platforms). CanSplit dit si CE jeu de parts est
// supporté (Stripe : un seul vendeur ; Adyen : plusieurs).
//
// Un provider qui n'est pas NativeSplitter (ou pour qui CanSplit est faux)
// refuse CheckoutRequest.Splits avec ErrUnsupported plutôt que de les ignorer :
// perdre silencieusement la part d'un vendeur serait pire qu'une erreur.
// Pour ceux-là, reverse après encaissement via Payouter (package marketplace).
type NativeSplitter interface {
	CanSplit(splits []Split) bool
}
