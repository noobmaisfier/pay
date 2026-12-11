package billing

import (
	"fmt"
	"math/big"
	"time"

	"github.com/noobmaisfier/pay"
)

// PlanChange est un changement de plan en attente.
//
// Deux sortes :
//   - Scheduled : prend effet à la fin de la période payée, sans prorata ni
//     remboursement (cas d'un downgrade). Aucune facture avant l'échéance.
//   - immédiat : l'abonné change tout de suite. Le temps non utilisé de l'ancien
//     plan est converti en crédit et déduit de la première facture du nouveau.
//     Si ce reste dû est positif, le changement n'a lieu QU'À LA RÉCEPTION DU
//     PAIEMENT (sans carte enregistrée, on ne peut pas passer un client sur un
//     plan supérieur avant qu'il ait payé).
type PlanChange struct {
	To        Plan
	At        time.Time // programmé : fin de la période payée ; immédiat : instant du changement
	Scheduled bool
	// Unused : crédit pour le temps non utilisé de l'ancien plan (immédiat).
	Unused int64
	// Due : montant à payer maintenant (immédiat). Zéro = appliqué sans paiement.
	Due pay.Money
	// NewCredit : solde de crédit une fois le changement appliqué.
	NewCredit int64
	// Reference de la facture du changement (Epoch+1, période 0), vide si Due est zéro.
	Reference string
}

// ChangeTiming choisit quand un changement de plan prend effet.
type ChangeTiming int

const (
	// TimingAuto : immédiat si le nouveau plan coûte plus cher par jour (upgrade),
	// fin de période sinon (downgrade).
	TimingAuto ChangeTiming = iota
	TimingImmediate
	TimingAtPeriodEnd
)

// ChangeOptions règle ChangePlan.
type ChangeOptions struct {
	Timing ChangeTiming
	// NoProration : pas de crédit pour le temps non utilisé (le client paie le
	// nouveau prix en entier, l'ancien temps est perdu). Rarement souhaitable.
	NoProration bool
}

// intervalDays : durées conventionnelles pour COMPARER des prix entre plans
// (mois = 30 jours, année = 365). N'intervient jamais dans le calcul des périodes.
func (p Plan) days() int64 {
	d := map[Interval]int64{Day: 1, Week: 7, Month: 30, Year: 365}[p.Interval]
	return d * int64(p.every())
}

// dearerThan : p coûte-t-il plus cher par jour que q ? (produit en croix, en entiers)
func (p Plan) dearerThan(q Plan) bool {
	return p.Price.Amount*q.days() > q.Price.Amount*p.days()
}

// prorate renvoie price × restant/total, arrondi à l'unité la plus proche, borné à [0, price].
func prorate(price int64, start, end, now time.Time) int64 {
	total := end.Sub(start)
	rem := end.Sub(now)
	switch {
	case price <= 0 || total <= 0 || rem <= 0:
		return 0
	case rem >= total:
		return price
	}
	num := new(big.Int).Mul(big.NewInt(price), big.NewInt(int64(rem)))
	den := big.NewInt(int64(total))
	num.Add(num, new(big.Int).Rsh(den, 1)) // +den/2 : arrondi à l'unité la plus proche
	return num.Div(num, den).Int64()
}

// ChangePlan change le plan de l'abonné.
//
//   - Pendant l'essai : le plan est simplement remplacé (aucun prorata, aucune facture).
//   - Programmé (fin de période) : (s, nil, nil), le changement s'applique tout seul
//     dans Evaluate, juste avant la facture suivante.
//   - Immédiat : si le crédit du temps non utilisé couvre le nouveau prix, le changement
//     est appliqué tout de suite et (s, nil, nil) est renvoyé ; sinon renvoie la
//     facture du reste à payer. L'abonné reste sur son ancien plan jusqu'à
//     ApplyPayment de cette facture (ou ChangeTTL, ou CancelPendingChange).
//
// Refusé si une facture est en attente, si une annulation est programmée, si la
// devise change, ou si l'abonnement n'est ni en essai ni actif et couvert.
func (s Subscription) ChangePlan(now time.Time, to Plan, o ChangeOptions) (Subscription, *Invoice, error) {
	if err := to.Validate(); err != nil {
		return s, nil, err
	}
	switch {
	case to.ID == s.Plan.ID:
		return s, nil, ErrSamePlan
	case to.Price.Currency != s.Plan.Price.Currency:
		return s, nil, ErrCurrencyChange
	case s.Pending != nil && !s.Pending.Scheduled:
		return s, nil, ErrChangePending
	case s.CancelAtPeriodEnd:
		return s, nil, fmt.Errorf("%w: a cancellation is scheduled", ErrNotChangeable)
	case s.InvoicedPeriods != s.PaidPeriods:
		return s, nil, ErrInvoiceOutstanding
	}

	if s.Status == StatusTrialing {
		s.Plan, s.Pending = to, nil
		return s, nil, nil
	}
	through := s.PaidThrough()
	if s.Status != StatusActive || s.PaidPeriods == 0 || !now.Before(through) {
		return s, nil, fmt.Errorf("%w: status %s", ErrNotChangeable, s.Status)
	}

	timing := o.Timing
	if timing == TimingAuto {
		timing = TimingAtPeriodEnd
		if to.dearerThan(s.Plan) {
			timing = TimingImmediate
		}
	}
	if timing == TimingAtPeriodEnd {
		s.Pending = &PlanChange{To: to, At: through, Scheduled: true}
		return s, nil, nil
	}

	var unused int64
	if !o.NoProration {
		unused = prorate(s.Plan.Price.Amount, s.PeriodStart(s.PaidPeriods-1), through, now)
	}
	available := s.Credit + unused
	due := max(0, to.Price.Amount-available)
	ch := &PlanChange{
		To:        to,
		At:        now,
		Unused:    unused,
		Due:       pay.New(due, to.Price.Currency),
		NewCredit: available - (to.Price.Amount - due),
	}
	if due == 0 { // le crédit couvre tout : pas de paiement, on applique tout de suite
		return s.startChange(ch), nil, nil
	}
	ch.Reference = Reference(s.ID, s.Epoch+1, 0)
	s.Pending = ch
	inv := s.changeInvoice(ch)
	return s, &inv, nil
}

// changeInvoice : première facture de la nouvelle phase d'un changement immédiat.
func (s Subscription) changeInvoice(ch *PlanChange) Invoice {
	end := add(ch.At, ch.To.Interval, ch.To.every())
	return Invoice{
		Reference:      Reference(s.ID, s.Epoch+1, 0),
		SubscriptionID: s.ID,
		Period:         0,
		PeriodStart:    ch.At,
		PeriodEnd:      end,
		Amount:         ch.Due,
		Description: fmt.Sprintf("Passage de %s à %s — %s au %s (crédit du temps non utilisé : %d)",
			s.Plan.Name, ch.To.Name, ch.At.Format("02/01/2006"), end.Format("02/01/2006"), ch.Unused),
	}
}

// startChange applique un changement immédiat (payé, ou couvert par le crédit) : nouvelle
// phase ancrée à l'instant du changement, première période déjà payée.
func (s Subscription) startChange(ch *PlanChange) Subscription {
	s.Epoch++
	s.Plan, s.Anchor, s.TrialEnd, s.Carry = ch.To, ch.At, time.Time{}, time.Time{}
	s.PaidPeriods, s.InvoicedPeriods, s.RemindersSent = 1, 1, 0
	s.Credit, s.Pending, s.Status = ch.NewCredit, nil, StatusActive
	return s
}

// startScheduled démarre la phase d'un changement programmé, à la fin de la période
// payée. La couverture est reportée (Carry) : l'abonné garde l'accès jusqu'à cette date.
func (s Subscription) startScheduled(ch *PlanChange) Subscription {
	s.Epoch++
	s.Plan, s.Anchor, s.Carry = ch.To, ch.At, ch.At
	s.PaidPeriods, s.InvoicedPeriods, s.RemindersSent = 0, 0, 0
	s.Pending = nil
	return s
}

// CancelPendingChange abandonne un changement de plan en attente (programmé, ou
// immédiat non payé). Pour un changement immédiat, expire aussi le lien de
// paiement : un paiement tardif donnerait ErrNoPendingChange.
func (s Subscription) CancelPendingChange() Subscription {
	s.Pending = nil
	return s
}
