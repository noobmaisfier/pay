package marketplace

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/noobmaisfier/pay"
)

// PayoutRecord est un reversement non terminal tel que ton app l'a en base
// (status reserved, pending ou ambiguous).
type PayoutRecord struct {
	Reference string
	Provider  string
	// ProviderPayoutID est connu si l'appel a répondu ; vide pour un reversement
	// "reserved" ou "ambiguous" (timeout) : on cherche alors par Reference.
	ProviderPayoutID string
}

// Verdict est ce que la relecture permet de conclure.
type Verdict string

const (
	// VerdictSucceeded : l'argent est parti. Marque le reversement succeeded.
	VerdictSucceeded Verdict = "succeeded"
	// VerdictFailed : il n'est pas parti (ou a été annulé). Marque-le failed ET
	// recrédite le vendeur avec PayoutReversedEntry si tu l'avais débité.
	VerdictFailed Verdict = "failed"
	// VerdictPending : toujours en cours chez le provider. Relis plus tard.
	VerdictPending Verdict = "pending"
	// VerdictNotFound : le provider ne connaît pas cette Reference. Avec un provider
	// idempotent (Wave, Stripe) tu peux rejouer le MÊME PayoutRequest sans risque ;
	// sinon vérifie à la main avant (PayDunya).
	VerdictNotFound Verdict = "not_found"
	// VerdictUnknown : impossible de relire (provider sans lecture, erreur réseau).
	VerdictUnknown Verdict = "unknown"
)

// Reconciliation est le résultat de la relecture d'un reversement.
type Reconciliation struct {
	Record  PayoutRecord
	Verdict Verdict
	Payout  *pay.Payout // état chez le provider, si trouvé
	// Duplicate : le provider a PLUSIEURS reversements pour cette Reference et au
	// moins deux ont abouti ou sont en cours. L'argent a peut-être été versé deux
	// fois : alerte un humain.
	Duplicate bool
	Err       error
}

// ReconcilePayouts relit chez les providers l'état de reversements non terminaux.
// Wave n'a pas de webhook de reversement : appelle ceci depuis un cron (toutes les
// quelques minutes) sur les reversements pending/ambiguous, puis applique les
// verdicts dans ta base. Une erreur sur un reversement n'arrête pas les autres.
func ReconcilePayouts(ctx context.Context, providers map[string]pay.Provider, records []PayoutRecord) []Reconciliation {
	out := make([]Reconciliation, 0, len(records))
	for _, rec := range records {
		out = append(out, reconcileOne(ctx, providers[rec.Provider], rec))
	}
	return out
}

func reconcileOne(ctx context.Context, p pay.Provider, rec PayoutRecord) Reconciliation {
	r := Reconciliation{Record: rec, Verdict: VerdictUnknown}
	if p == nil {
		r.Err = fmt.Errorf("marketplace: unknown provider %q", rec.Provider)
		return r
	}

	// 1. id connu : lecture directe
	if po, ok := p.(pay.Payouter); ok && rec.ProviderPayoutID != "" {
		got, err := po.GetPayout(ctx, rec.ProviderPayoutID)
		switch {
		case err == nil:
			r.Payout, r.Verdict = got, verdictOf(got.Status)
			return r
		case errors.Is(err, pay.ErrUnsupported): // pas de lecture par id : on tente la recherche
		case errors.Is(err, pay.ErrNotFound):
			r.Verdict = VerdictNotFound
			return r
		default:
			r.Err = err
			return r
		}
	}

	// 2. recherche par Reference
	pf, ok := p.(pay.PayoutFinder)
	if !ok {
		r.Err = fmt.Errorf("marketplace: %s cannot be re-read (no GetPayout, no PayoutFinder): check its dashboard by hand", rec.Provider)
		return r
	}
	found, err := pf.FindPayoutByReference(ctx, rec.Reference)
	if err != nil {
		r.Err = err
		return r
	}
	if len(found) == 0 {
		r.Verdict = VerdictNotFound
		return r
	}
	live := 0
	best := found[0]
	for _, f := range found {
		if f.Status == pay.PayoutSucceeded || f.Status == pay.PayoutPending {
			live++
		}
		if rank(f.Status) > rank(best.Status) {
			best = f
		}
	}
	r.Payout, r.Verdict, r.Duplicate = &best, verdictOf(best.Status), live > 1
	return r
}

func verdictOf(s pay.PayoutStatus) Verdict {
	switch s {
	case pay.PayoutSucceeded:
		return VerdictSucceeded
	case pay.PayoutFailed, pay.PayoutReversed:
		return VerdictFailed
	default:
		return VerdictPending
	}
}

// rank : succeeded l'emporte sur pending, qui l'emporte sur failed/reversed.
func rank(s pay.PayoutStatus) int {
	switch s {
	case pay.PayoutSucceeded:
		return 3
	case pay.PayoutPending:
		return 2
	default:
		return 1
	}
}

// WaitOptions règle WaitForPayout.
type WaitOptions struct {
	Interval time.Duration // première pause (défaut 1 s) ; ×1,5 jusqu'à MaxInterval
	Max      time.Duration // pause maximale (défaut 5 s)
	Timeout  time.Duration // durée totale (défaut 30 s)
	// Injectables pour les tests.
	Sleep func(ctx context.Context, d time.Duration) error
	Now   func() time.Time
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ErrStillPending : le délai est écoulé et le reversement est toujours en cours.
// Ce n'est pas un échec : confie-le à ReconcilePayouts.
var ErrStillPending = errors.New("marketplace: payout still pending")

// WaitForPayout relit un reversement jusqu'à un état terminal. À utiliser juste
// après Payouter.Payout quand il répond "processing" (Wave). Si le délai est
// dépassé, renvoie le dernier état connu avec ErrStillPending.
func WaitForPayout(ctx context.Context, p pay.Payouter, id string, o WaitOptions) (*pay.Payout, error) {
	if o.Interval <= 0 {
		o.Interval = time.Second
	}
	if o.Max <= 0 {
		o.Max = 5 * time.Second
	}
	if o.Timeout <= 0 {
		o.Timeout = 30 * time.Second
	}
	sleep, now := o.Sleep, o.Now
	if sleep == nil {
		sleep = defaultSleep
	}
	if now == nil {
		now = time.Now
	}
	deadline := now().Add(o.Timeout)
	wait := o.Interval
	var last *pay.Payout
	for {
		got, err := p.GetPayout(ctx, id)
		if err != nil {
			var pe *pay.Error
			if !(errors.As(err, &pe) && pe.Retryable) { // une panne passagère ne doit pas faire croire à un échec
				return last, err
			}
		} else {
			last = got
			if got.Status != pay.PayoutPending {
				return got, nil
			}
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return last, ErrStillPending
		}
		if err := sleep(ctx, min(wait, remaining)); err != nil {
			return last, err
		}
		wait = min(wait*3/2, o.Max)
	}
}
