// Package billing gère les abonnements : calendrier de facturation, factures,
// relances, délai de grâce et accès. Il est PUR : ni base de données, ni
// horloge cachée, ni réseau. Ton app charge la Subscription, appelle ces
// fonctions avec `now`, exécute les Actions renvoyées et sauvegarde le résultat.
//
// Modèle pensé pour Wave, PayDunya et Adyen Pay by Link, qui n'ont PAS de
// prélèvement automatique : chaque période est une facture payée par un lien
// (Charge), générée quelques jours avant l'échéance, relancée si besoin. Les
// providers avec récurrence native (cartes) peuvent s'y brancher en payant
// la facture hors session ; la logique de calendrier reste la même.
package billing

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/noobmaisfier/pay"
)

// Interval est l'unité de la périodicité d'un plan.
type Interval string

const (
	Day   Interval = "day"
	Week  Interval = "week"
	Month Interval = "month"
	Year  Interval = "year"
)

// Plan est une offre récurrente.
type Plan struct {
	ID        string
	Name      string
	Price     pay.Money
	Interval  Interval
	Every     int // tous les N intervalles (0 = 1)
	TrialDays int // essai gratuit avant la première facture
}

func (p Plan) every() int {
	if p.Every <= 0 {
		return 1
	}
	return p.Every
}

// Validate vérifie le plan.
func (p Plan) Validate() error {
	switch {
	case p.ID == "":
		return errors.New("billing: plan ID is required")
	case !p.Price.IsPositive() || p.Price.Currency == "":
		return errors.New("billing: plan price must be positive with a currency")
	case p.Interval != Day && p.Interval != Week && p.Interval != Month && p.Interval != Year:
		return fmt.Errorf("billing: unknown interval %q", p.Interval)
	case p.TrialDays < 0:
		return errors.New("billing: negative trial")
	}
	return nil
}

// add décale t de n intervalles. Les mois et années gardent le jour d'ancrage
// (31 janvier + 1 mois = 28/29 février, mais + 2 mois = 31 mars) : on calcule
// toujours depuis l'ancre, jamais de période en période, donc pas de dérive.
func add(t time.Time, iv Interval, n int) time.Time {
	switch iv {
	case Day:
		return t.AddDate(0, 0, n)
	case Week:
		return t.AddDate(0, 0, 7*n)
	case Year:
		n *= 12
		fallthrough
	default:
		y, m, d := t.Date()
		first := time.Date(y, m+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
		last := time.Date(first.Year(), first.Month()+1, 0, 0, 0, 0, 0, t.Location()).Day()
		if d > last {
			d = last
		}
		return time.Date(first.Year(), first.Month(), d, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
	}
}

// Status est l'état persistable d'un abonnement (utile pour tes requêtes SQL).
type Status string

const (
	StatusIncomplete Status = "incomplete" // première facture en attente (pas d'essai)
	StatusTrialing   Status = "trialing"
	StatusActive     Status = "active"
	StatusPastDue    Status = "past_due" // échéance passée, dans le délai de grâce
	StatusExpired    Status = "expired"  // non payé au-delà de la grâce : accès coupé
	StatusCanceled   Status = "canceled"
)

// Subscription est l'état d'un abonnement. C'est une valeur : les fonctions
// la renvoient modifiée, ne la mutent pas.
type Subscription struct {
	ID         string
	CustomerID string
	Plan       Plan
	Status     Status

	Anchor    time.Time // début de la période 0 (après l'essai)
	TrialEnd  time.Time // zéro si pas d'essai
	CreatedAt time.Time
	// Epoch numérote les "phases" du calendrier : il augmente à chaque Reactivate et
	// à chaque changement de plan qui redémarre le calendrier. Il rend les
	// références de facture uniques même quand la période repart de zéro.
	Epoch int
	// Carry : fin de couverture reportée de la phase précédente (changement de plan
	// programmé). Zéro pour un abonnement qui n'a jamais été payé.
	Carry time.Time
	// Credit : solde de crédit (unités minimales de la devise du plan), déduit
	// automatiquement des prochaines factures (temps non utilisé d'un ancien plan).
	Credit int64
	// Pending : changement de plan en attente (programmé, ou immédiat en attente de paiement).
	Pending *PlanChange

	PaidPeriods     int // périodes payées, de façon contiguë depuis 0
	InvoicedPeriods int // périodes pour lesquelles une facture a été émise
	RemindersSent   int // relances envoyées pour la période impayée en cours

	CancelAtPeriodEnd bool
	CanceledAt        time.Time
}

// New crée un abonnement. Avec essai : trialing, première facture à la fin de
// l'essai. Sans essai : incomplete, première facture immédiate (Evaluate).
func New(id, customerID string, plan Plan, start time.Time) (Subscription, error) {
	if id == "" || customerID == "" {
		return Subscription{}, errors.New("billing: subscription and customer ids are required")
	}
	if err := plan.Validate(); err != nil {
		return Subscription{}, err
	}
	s := Subscription{ID: id, CustomerID: customerID, Plan: plan, CreatedAt: start, Anchor: start, Status: StatusIncomplete}
	if plan.TrialDays > 0 {
		s.TrialEnd = start.AddDate(0, 0, plan.TrialDays)
		s.Anchor, s.Status = s.TrialEnd, StatusTrialing
	}
	return s, nil
}

// PeriodStart / PeriodEnd bornent la période n.
func (s Subscription) PeriodStart(n int) time.Time {
	return add(s.Anchor, s.Plan.Interval, n*s.Plan.every())
}
func (s Subscription) PeriodEnd(n int) time.Time { return s.PeriodStart(n + 1) }

// PaidThrough est la fin de la couverture payée : fin de la dernière période
// payée, ou Carry tant que la première période d'une nouvelle phase n'est pas payée.
// Zéro si l'abonnement n'a jamais été payé.
func (s Subscription) PaidThrough() time.Time {
	if s.PaidPeriods == 0 {
		return s.Carry
	}
	return s.PeriodEnd(s.PaidPeriods - 1)
}

// Invoice est la facture d'une période.
type Invoice struct {
	Reference      string // = CheckoutRequest.Reference ; ParseReference la décode
	SubscriptionID string
	Period         int
	PeriodStart    time.Time
	PeriodEnd      time.Time
	Amount         pay.Money
	Description    string
}

// Reference : "sub_<id>_<epoch>_<période>". Alphanumérique + underscores, donc
// acceptée par tous les providers (Stripe est le plus strict).
func Reference(subID string, epoch, period int) string {
	return "sub_" + subID + "_" + strconv.Itoa(epoch) + "_" + strconv.Itoa(period)
}

// ParseReference décode une référence de facture. ok=false si ce n'est pas
// une référence d'abonnement (ex. une commande normale).
func ParseReference(ref string) (subID string, epoch, period int, ok bool) {
	if !strings.HasPrefix(ref, "sub_") {
		return "", 0, 0, false
	}
	rest := strings.TrimPrefix(ref, "sub_")
	i := strings.LastIndex(rest, "_")
	if i < 0 {
		return "", 0, 0, false
	}
	n, err1 := strconv.Atoi(rest[i+1:])
	rest = rest[:i]
	j := strings.LastIndex(rest, "_")
	if j <= 0 {
		return "", 0, 0, false
	}
	e, err2 := strconv.Atoi(rest[j+1:])
	if err1 != nil || err2 != nil || n < 0 || e < 0 {
		return "", 0, 0, false
	}
	return rest[:j], e, n, true
}

// creditApplied est le crédit déduit de la prochaine facture (jamais plus que le prix).
func (s Subscription) creditApplied() int64 {
	return min(s.Credit, s.Plan.Price.Amount)
}

// InvoiceFor construit la facture de la période n. La période à payer ensuite
// (n == PaidPeriods) est nette du crédit disponible ; une facture à zéro est
// réglée par le crédit sans paiement (Evaluate émet alors ActionPaidByCredit).
func (s Subscription) InvoiceFor(n int) Invoice {
	amount := s.Plan.Price
	desc := fmt.Sprintf("%s — %s au %s", s.Plan.Name, s.PeriodStart(n).Format("02/01/2006"), s.PeriodEnd(n).Format("02/01/2006"))
	if n == s.PaidPeriods && s.Credit > 0 {
		c := s.creditApplied()
		amount = pay.New(amount.Amount-c, amount.Currency)
		desc += fmt.Sprintf(" (crédit de %d déduit)", c)
	}
	return Invoice{
		Reference:      Reference(s.ID, s.Epoch, n),
		SubscriptionID: s.ID,
		Period:         n,
		PeriodStart:    s.PeriodStart(n),
		PeriodEnd:      s.PeriodEnd(n),
		Amount:         amount,
		Description:    desc,
	}
}

// Erreurs de ApplyPayment et ChangePlan.
var (
	ErrWrongSubscription = errors.New("billing: reference belongs to another subscription")
	// ErrExpired : paiement reçu pour un abonnement expiré ou annulé. L'argent est
	// bien encaissé : soit tu rembourses (pay.Refunder), soit tu appelles
	// ApplyLatePayment pour le réactiver. Ne l'ignore jamais.
	ErrExpired        = errors.New("billing: subscription expired or canceled")
	ErrOutOfOrder     = errors.New("billing: period paid before the previous ones")
	ErrAmountMismatch = errors.New("billing: paid amount differs from the invoice")
	// ErrNoPendingChange : paiement reçu pour la facture d'un changement de plan qui
	// n'est plus en attente (annulé ou expiré). L'argent est encaissé : rembourse-le,
	// ou refais ChangePlan puis applique le paiement.
	ErrNoPendingChange = errors.New("billing: payment for a plan change that is no longer pending")

	ErrSamePlan           = errors.New("billing: already on this plan")
	ErrCurrencyChange     = errors.New("billing: a plan change cannot change the currency")
	ErrNotChangeable      = errors.New("billing: subscription cannot change plan in its current state")
	ErrInvoiceOutstanding = errors.New("billing: an invoice is outstanding, pay or let it expire first")
	ErrChangePending      = errors.New("billing: a plan change is already waiting for payment")
)

// ApplyPayment enregistre le paiement de la facture `ref` (reçu via
// payment.succeeded). Idempotent : une période déjà payée renvoie
// (s, false, nil), donc un webhook rejoué est sans effet. paid doit égaler le
// montant de la facture (prix net du crédit déduit, ou montant d'un changement
// de plan) : vérifie ce que le provider a réellement encaissé, pas ce que tu avais demandé.
func (s Subscription) ApplyPayment(ref string, paid pay.Money) (Subscription, bool, error) {
	id, epoch, n, ok := ParseReference(ref)
	if !ok || id != s.ID {
		return s, false, ErrWrongSubscription
	}
	// facture d'un changement de plan immédiat : elle ouvre la phase suivante
	if ch := s.Pending; ch != nil && !ch.Scheduled && ref == ch.Reference {
		if paid != ch.Due {
			return s, false, fmt.Errorf("%w: got %v, want %v", ErrAmountMismatch, paid, ch.Due)
		}
		return s.startChange(ch), true, nil
	}
	switch {
	case epoch < s.Epoch || epoch == s.Epoch && n < s.PaidPeriods:
		return s, false, nil // ancienne phase ou période déjà payée
	case epoch == s.Epoch+1 && n == 0:
		return s, false, ErrNoPendingChange
	case epoch > s.Epoch:
		return s, false, ErrWrongSubscription
	case s.Status == StatusExpired || s.Status == StatusCanceled:
		return s, false, ErrExpired
	case n > s.PaidPeriods:
		return s, false, ErrOutOfOrder
	}
	if want := s.InvoiceFor(n).Amount; paid != want {
		return s, false, fmt.Errorf("%w: got %v, want %v", ErrAmountMismatch, paid, want)
	}
	s.Credit -= s.creditApplied()
	s.PaidPeriods++
	if s.InvoicedPeriods < s.PaidPeriods {
		s.InvoicedPeriods = s.PaidPeriods
	}
	s.RemindersSent = 0
	s.Status = StatusActive
	return s, true, nil
}

// ApplyLatePayment réactive un abonnement expiré ou annulé à partir d'un
// paiement reçu après coup : le calendrier repart de `now` (nouvelle Epoch) et
// la première période est payée. À utiliser quand ApplyPayment renvoie ErrExpired
// et que tu choisis de garder le client plutôt que de le rembourser.
func (s Subscription) ApplyLatePayment(now time.Time, paid pay.Money) (Subscription, error) {
	if paid != s.Plan.Price {
		return s, fmt.Errorf("%w: got %v, want %v", ErrAmountMismatch, paid, s.Plan.Price)
	}
	s = s.Reactivate(now)
	s.PaidPeriods, s.InvoicedPeriods, s.Status = 1, 1, StatusActive
	return s, nil
}

// Cancel annule l'abonnement. atPeriodEnd : il reste actif jusqu'à la fin de
// la période payée et plus aucune facture n'est émise. Sinon : annulation
// immédiate (aucun remboursement calculé ici : fais-le avec pay.Refunder).
func (s Subscription) Cancel(now time.Time, atPeriodEnd bool) Subscription {
	s.Pending = nil
	if atPeriodEnd && !s.PaidThrough().IsZero() && now.Before(s.PaidThrough()) {
		s.CancelAtPeriodEnd = true
		return s
	}
	s.CanceledAt, s.Status = now, StatusCanceled
	return s
}

// Reactivate relance un abonnement expiré ou annulé : le calendrier repart de
// `now`, avec une nouvelle Epoch (références de facture neuves). L'ancien essai
// n'est pas rendu.
func (s Subscription) Reactivate(now time.Time) Subscription {
	s.Epoch++
	s.Anchor, s.TrialEnd, s.Carry, s.Pending = now, time.Time{}, time.Time{}, nil
	s.PaidPeriods, s.InvoicedPeriods, s.RemindersSent = 0, 0, 0
	s.CancelAtPeriodEnd, s.CanceledAt = false, time.Time{}
	s.Status = StatusIncomplete
	return s
}

// Policy règle le calendrier de relance.
type Policy struct {
	// InvoiceLead : la facture de la période suivante est émise à cette durée
	// avant l'échéance (défaut 3 jours).
	InvoiceLead time.Duration
	// ReminderOffsets : relances APRÈS l'échéance (défaut 0, 2 j, 5 j).
	ReminderOffsets []time.Duration
	// Grace : au-delà, l'abonnement expire (défaut 7 jours après l'échéance).
	Grace time.Duration
	// AccessDuringGrace : l'abonné garde l'accès pendant la grâce (défaut true côté
	// DefaultPolicy).
	AccessDuringGrace bool
	// IncompleteTTL : délai pour payer la toute première facture sans essai (défaut 48 h).
	IncompleteTTL time.Duration
	// ChangeTTL : durée pendant laquelle la facture d'un changement de plan immédiat
	// peut être payée avant d'être abandonnée (défaut 48 h).
	ChangeTTL time.Duration
}

func (p Policy) changeTTL() time.Duration {
	if p.ChangeTTL > 0 {
		return p.ChangeTTL
	}
	return 48 * time.Hour
}

// DefaultPolicy est un réglage raisonnable pour du mobile money.
func DefaultPolicy() Policy {
	return Policy{
		InvoiceLead:       3 * 24 * time.Hour,
		ReminderOffsets:   []time.Duration{0, 48 * time.Hour, 120 * time.Hour},
		Grace:             7 * 24 * time.Hour,
		AccessDuringGrace: true,
		IncompleteTTL:     48 * time.Hour,
		ChangeTTL:         48 * time.Hour,
	}
}

// ActionType dit ce que ton app doit faire.
type ActionType string

const (
	// ActionIssueInvoice : crée un lien de paiement (Charge) et envoie-le au client.
	ActionIssueInvoice ActionType = "issue_invoice"
	// ActionSendReminder : relance le client (renvoie le lien, ou recrées-en un si expiré).
	ActionSendReminder ActionType = "send_reminder"
	// ActionExpire : coupe l'accès et préviens le client.
	ActionExpire ActionType = "expire"
	// ActionPaidByCredit : la facture (montant 0) est réglée par le crédit, sans paiement.
	// Enregistre-la ; il n'y a rien à encaisser.
	ActionPaidByCredit ActionType = "paid_by_credit"
	// ActionChangeExpired : la facture d'un changement de plan n'a pas été payée à temps.
	// L'abonnement reste sur son plan ; expire le lien de paiement (pay.Expirer).
	ActionChangeExpired ActionType = "change_expired"
)

// Action est une tâche à exécuter par ton app après Evaluate.
type Action struct {
	Type    ActionType
	Invoice Invoice
}

func (p Policy) orDefault() Policy {
	if p.InvoiceLead == 0 && len(p.ReminderOffsets) == 0 && p.Grace == 0 && p.IncompleteTTL == 0 && !p.AccessDuringGrace {
		return DefaultPolicy()
	}
	return p
}

// Evaluate fait avancer l'abonnement à l'instant `now` : met à jour Status et
// les compteurs, et renvoie les actions à exécuter. Appelle-le périodiquement
// (cron horaire) sur les abonnements non terminaux, puis sauvegarde le résultat.
// Idempotent : un second appel au même `now` ne renvoie aucune action.
// Une Policy vide équivaut à DefaultPolicy().
func (s Subscription) Evaluate(now time.Time, p Policy) (Subscription, []Action) {
	p = p.orDefault()
	if s.Status == StatusCanceled || s.Status == StatusExpired {
		return s, nil
	}
	var actions []Action

	// un changement immédiat jamais payé est abandonné : l'abonné reste sur son plan
	if ch := s.Pending; ch != nil && !ch.Scheduled && !now.Before(ch.At.Add(p.changeTTL())) {
		actions = append(actions, Action{ActionChangeExpired, s.changeInvoice(ch)})
		s.Pending = nil
	}

	// issue émet la facture de la période n. Un changement programmé démarre sa
	// nouvelle phase ici, juste avant sa première facture. Une facture nette de
	// crédit à zéro est réglée sans paiement.
	issue := func(n int) {
		if ch := s.Pending; ch != nil && ch.Scheduled && n == s.PaidPeriods {
			s = s.startScheduled(ch)
			n = 0
		}
		inv := s.InvoiceFor(n)
		if inv.Amount.Amount == 0 {
			s.Credit -= s.creditApplied()
			s.PaidPeriods, s.InvoicedPeriods, s.RemindersSent, s.Status = n+1, n+1, 0, StatusActive
			actions = append(actions, Action{ActionPaidByCredit, inv})
			return
		}
		s.InvoicedPeriods = n + 1
		actions = append(actions, Action{ActionIssueInvoice, inv})
	}

	through := s.PaidThrough()
	next := s.PaidPeriods // période à payer ensuite

	// fin d'une annulation programmée
	if s.CancelAtPeriodEnd && !through.IsZero() && !now.Before(through) {
		s.Status, s.CanceledAt = StatusCanceled, through
		return s, actions
	}

	// pendant l'essai : facture de la période 0 quelques jours avant la fin
	if through.IsZero() && !s.TrialEnd.IsZero() && now.Before(s.TrialEnd) {
		s.Status = StatusTrialing
		if s.InvoicedPeriods == 0 && !now.Before(s.TrialEnd.Add(-p.InvoiceLead)) {
			issue(0)
		}
		return s, actions
	}

	// période payée en cours : facture de la suivante à l'approche de l'échéance
	if !through.IsZero() && now.Before(through) {
		s.Status = StatusActive
		if !s.CancelAtPeriodEnd && s.InvoicedPeriods == next && !now.Before(through.Add(-p.InvoiceLead)) {
			issue(next)
		}
		return s, actions
	}

	// paiement dû : échéance de la période `next`
	if s.InvoicedPeriods == next { // jamais émise (cron en panne) : rattrape
		issue(next)
		if t := s.PaidThrough(); !t.IsZero() && now.Before(t) { // réglée par le crédit
			s.Status = StatusActive
			return s, actions
		}
	}
	through, next = s.PaidThrough(), s.PaidPeriods
	dueAt := through
	if through.IsZero() {
		dueAt = s.Anchor
	}
	incomplete := through.IsZero() && s.TrialEnd.IsZero() // première facture, sans essai
	deadline := dueAt.Add(p.Grace)
	if incomplete {
		deadline = dueAt.Add(p.IncompleteTTL)
	}
	if !now.Before(deadline) {
		s.Status = StatusExpired
		return s, append(actions, Action{ActionExpire, s.InvoiceFor(next)})
	}
	if incomplete {
		s.Status = StatusIncomplete // pas de relance : la facture vient d'être envoyée
		return s, actions
	}
	s.Status = StatusPastDue
	// une relance par passage, même si le cron a manqué plusieurs échéances
	if s.RemindersSent < len(p.ReminderOffsets) && !now.Before(dueAt.Add(p.ReminderOffsets[s.RemindersSent])) {
		s.RemindersSent++
		actions = append(actions, Action{ActionSendReminder, s.InvoiceFor(next)})
	}
	return s, actions
}

// HasAccess dit si l'abonné doit avoir accès au service à l'instant now.
func (s Subscription) HasAccess(now time.Time, p Policy) bool {
	p = p.orDefault()
	if s.Status == StatusCanceled || s.Status == StatusExpired {
		return false
	}
	through := s.PaidThrough()
	if through.IsZero() { // jamais payé : seul l'essai donne accès
		return !s.TrialEnd.IsZero() && now.Before(s.TrialEnd)
	}
	return now.Before(through) || (p.AccessDuringGrace && now.Before(through.Add(p.Grace)))
}

// Creator est satisfait par *pay.Router (et par tout pay.Provider).
type Creator interface {
	CreateCheckout(ctx context.Context, req pay.CheckoutRequest) (*pay.Checkout, error)
}

// ChargeOptions complète une facture pour créer le lien de paiement.
type ChargeOptions struct {
	SuccessURL    string
	CancelURL     string
	CustomerEmail string
}

// Charge crée le lien de paiement d'une facture. La Reference est celle de la
// facture, donc payment.succeeded te la rend et ApplyPayment fait le reste.
func Charge(ctx context.Context, c Creator, inv Invoice, o ChargeOptions) (*pay.Checkout, error) {
	return c.CreateCheckout(ctx, pay.CheckoutRequest{
		Reference:      inv.Reference,
		Amount:         inv.Amount,
		Description:    inv.Description,
		SuccessURL:     o.SuccessURL,
		CancelURL:      o.CancelURL,
		CustomerEmail:  o.CustomerEmail,
		Metadata:       map[string]string{"subscription_id": inv.SubscriptionID},
		IdempotencyKey: inv.Reference,
	})
}
