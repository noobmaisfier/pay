package marketplace

import (
	"errors"
	"fmt"
	"time"

	"github.com/noobmaisfier/pay"
)

// Kind classe une écriture.
type Kind string

const (
	KindSale            Kind = "sale"             // vendeur : + net
	KindFee             Kind = "fee"              // plateforme : + commission
	KindRefund          Kind = "refund"           // vendeur : − part du remboursement
	KindRefundFee       Kind = "refund_fee"       // plateforme : − commission restituée
	KindDispute         Kind = "dispute"          // vendeur : − litige (+ frais)
	KindDisputeReversal Kind = "dispute_reversal" // vendeur : + litige gagné
	KindPayout          Kind = "payout"           // vendeur : − reversement
	KindPayoutReversed  Kind = "payout_reversed"  // vendeur : + reversement annulé
)

// PlatformAccount est le compte de la plateforme (commissions).
const PlatformAccount = "platform"

// SellerAccount nomme le compte d'un vendeur.
func SellerAccount(id string) string { return "seller:" + id }

// Entry est une écriture du grand livre. Amount est signé : positif = ce que la
// plateforme doit en plus au compte (ou son revenu pour PlatformAccount),
// négatif = ce qui est repris ou déjà versé.
//
// Key est déterministe : mets-la sous contrainte UNIQUE. Rejouer un webhook ou
// recalculer les écritures redonne les mêmes clés, donc rien n'est compté deux fois.
type Entry struct {
	Key     string
	Account string
	Kind    Kind
	Amount  pay.Money
	Ref     string // commande, remboursement, litige ou reversement concerné
	At      time.Time
}

// SaleEntries : à l'encaissement (payment.succeeded), crédite chaque vendeur de
// son net et la plateforme de sa commission.
func SaleEntries(orderRef string, shares []Share, at time.Time) []Entry {
	var out []Entry
	for _, sh := range shares {
		out = append(out, Entry{
			Key: "sale:" + orderRef + ":" + sh.SellerID, Account: SellerAccount(sh.SellerID),
			Kind: KindSale, Amount: sh.Net, Ref: orderRef, At: at,
		})
		if sh.Fee.Amount > 0 {
			out = append(out, Entry{
				Key: "fee:" + orderRef + ":" + sh.SellerID, Account: PlatformAccount,
				Kind: KindFee, Amount: sh.Fee, Ref: orderRef, At: at,
			})
		}
	}
	return out
}

// RefundPolicy dit ce que devient la commission quand un client est remboursé.
type RefundPolicy int

const (
	// FeeRefundedProportionally : la plateforme rend sa commission au prorata
	// du remboursement (défaut, le plus courant).
	FeeRefundedProportionally RefundPolicy = iota
	// FeeKept : la plateforme garde sa commission ; le vendeur supporte tout.
	FeeKept
	// FeeRefunded : la plateforme rend sa commission en premier, jusqu'à
	// concurrence du remboursement.
	FeeRefunded
)

func feeBack(p RefundPolicy, fee, gross, refund int64) int64 {
	switch p {
	case FeeKept:
		return 0
	case FeeRefunded:
		if refund < fee {
			return refund
		}
		return fee
	default:
		if gross == 0 {
			return 0
		}
		// fee*refund/gross arrondi, sans débordement
		fb := (fee/gross)*refund + ((fee%gross)*refund+gross/2)/gross
		if fb > fee {
			fb = fee
		}
		return fb
	}
}

// RefundEntries : à refund.succeeded, répartit le remboursement entre les
// vendeurs au prorata de leur brut, puis reprend à chacun sa part, nette de la
// commission restituée par la plateforme. refundID rend les clés uniques.
func RefundEntries(orderRef, refundID string, shares []Share, refund pay.Money, policy RefundPolicy, at time.Time) ([]Entry, error) {
	alloc, err := allocate(shares, refund)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for i, sh := range shares {
		r := alloc[i]
		if r == 0 {
			continue
		}
		fb := feeBack(policy, sh.Fee.Amount, sh.Gross.Amount, r)
		out = append(out, Entry{
			Key: "refund:" + refundID + ":" + sh.SellerID, Account: SellerAccount(sh.SellerID),
			Kind: KindRefund, Amount: pay.New(-(r - fb), refund.Currency), Ref: orderRef, At: at,
		})
		if fb > 0 {
			out = append(out, Entry{
				Key: "refund_fee:" + refundID + ":" + sh.SellerID, Account: PlatformAccount,
				Kind: KindRefundFee, Amount: pay.New(-fb, refund.Currency), Ref: orderRef, At: at,
			})
		}
	}
	return out, nil
}

func allocate(shares []Share, amount pay.Money) ([]int64, error) {
	if len(shares) == 0 {
		return nil, errors.New("marketplace: no shares")
	}
	var gross int64
	w := make([]int64, len(shares))
	for i, sh := range shares {
		if sh.Gross.Currency != amount.Currency {
			return nil, fmt.Errorf("marketplace: currency %s differs from order currency %s", amount.Currency, sh.Gross.Currency)
		}
		w[i], gross = sh.Gross.Amount, gross+sh.Gross.Amount
	}
	if amount.Amount <= 0 || amount.Amount > gross {
		return nil, fmt.Errorf("marketplace: amount %d must be within 1..%d", amount.Amount, gross)
	}
	return Allocate(amount.Amount, w)
}

// DisputeEntries : à dispute.opened avec fonds débités (Dispute.FundsWithdrawn),
// reprend le montant au(x) vendeur(s) au prorata, plus les frais de litige du
// provider si tu les leur répercutes (providerFee peut être zéro). La
// plateforme n'encaisse rien : c'est une perte reportée sur le vendeur.
func DisputeEntries(orderRef, disputeID string, shares []Share, amount, providerFee pay.Money, at time.Time) ([]Entry, error) {
	return disputeLegs(orderRef, disputeID, shares, amount, providerFee, at, false)
}

// DisputeWonEntries : à dispute.won, restitue exactement ce que DisputeEntries a repris.
func DisputeWonEntries(orderRef, disputeID string, shares []Share, amount, providerFee pay.Money, at time.Time) ([]Entry, error) {
	return disputeLegs(orderRef, disputeID, shares, amount, providerFee, at, true)
}

func disputeLegs(orderRef, disputeID string, shares []Share, amount, fee pay.Money, at time.Time, reverse bool) ([]Entry, error) {
	alloc, err := allocate(shares, amount)
	if err != nil {
		return nil, err
	}
	var feeAlloc []int64
	if fee.Amount > 0 {
		if feeAlloc, err = Allocate(fee.Amount, grossWeights(shares)); err != nil {
			return nil, err
		}
	}
	kind, key, sign := KindDispute, "dispute:", int64(-1)
	if reverse {
		kind, key, sign = KindDisputeReversal, "dispute_won:", 1
	}
	var out []Entry
	for i, sh := range shares {
		v := alloc[i]
		if feeAlloc != nil {
			v += feeAlloc[i]
		}
		if v == 0 {
			continue
		}
		out = append(out, Entry{
			Key: key + disputeID + ":" + sh.SellerID, Account: SellerAccount(sh.SellerID),
			Kind: kind, Amount: pay.New(sign*v, amount.Currency), Ref: orderRef, At: at,
		})
	}
	return out, nil
}

func grossWeights(shares []Share) []int64 {
	w := make([]int64, len(shares))
	for i, s := range shares {
		w[i] = s.Gross.Amount
	}
	return w
}

// PayoutEntry : quand un reversement part (ou réussit), débite le vendeur.
func PayoutEntry(payoutRef, sellerID string, amount pay.Money, at time.Time) Entry {
	return Entry{
		Key: "payout:" + payoutRef, Account: SellerAccount(sellerID),
		Kind: KindPayout, Amount: pay.New(-amount.Amount, amount.Currency), Ref: payoutRef, At: at,
	}
}

// PayoutReversedEntry : si le provider annule le reversement, recrédite le vendeur.
func PayoutReversedEntry(payoutRef, sellerID string, amount pay.Money, at time.Time) Entry {
	return Entry{
		Key: "payout_reversed:" + payoutRef, Account: SellerAccount(sellerID),
		Kind: KindPayoutReversed, Amount: pay.New(amount.Amount, amount.Currency), Ref: payoutRef, At: at,
	}
}

// Balance additionne les écritures par compte pour une devise. En production,
// fais la même somme en SQL (SUM(amount) GROUP BY account) : c'est la même règle.
func Balance(entries []Entry, currency string) map[string]int64 {
	out := map[string]int64{}
	for _, e := range entries {
		if e.Amount.Currency == currency {
			out[e.Account] += e.Amount.Amount
		}
	}
	return out
}

// Available est ce qu'un compte peut se faire reverser maintenant : les crédits
// (ventes, litiges gagnés...) ne comptent qu'après `hold` (délai de sécurité
// pour absorber remboursements et litiges), les débits comptent tout de suite.
// Jamais négatif.
func Available(entries []Entry, account, currency string, now time.Time, hold time.Duration) int64 {
	var v int64
	for _, e := range entries {
		if e.Account != account || e.Amount.Currency != currency {
			continue
		}
		switch {
		case e.Amount.Amount < 0: // débits : toujours appliqués
			v += e.Amount.Amount
		case !e.At.After(now.Add(-hold)): // crédits : seulement une fois le délai écoulé
			v += e.Amount.Amount
		}
	}
	if v < 0 {
		return 0
	}
	return v
}

// ScheduledPayout prépare un reversement périodique (ex. chaque semaine) si le
// disponible atteint le minimum : en regroupant, tu paies moins de frais chez
// Wave. periodKey rend la Reference stable pour la période ("2026-W50").
func ScheduledPayout(sellerID, account, periodKey string, available, minimum pay.Money) (*pay.PayoutRequest, bool) {
	if available.Amount <= 0 || available.Amount < minimum.Amount || available.Currency != minimum.Currency {
		return nil, false
	}
	return &pay.PayoutRequest{
		Reference: "po:" + sellerID + ":" + periodKey,
		Amount:    available,
		Recipient: pay.Recipient{Account: account},
	}, true
}
