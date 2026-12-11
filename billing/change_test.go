package billing_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/billing"
)

func plan(id string, price int64, iv billing.Interval) billing.Plan {
	return billing.Plan{ID: id, Name: strings.ToUpper(id), Price: pay.XOF(price), Interval: iv}
}

var (
	pro      = plan("pro", 15000, billing.Month)
	business = plan("business", 30000, billing.Month)
	basic    = plan("basic", 5000, billing.Month)
	annual   = plan("annual", 150000, billing.Year)
)

// paidPro : abonnement Pro payé pour janvier 2026 (1er janvier → 1er février, 31 jours).
func paidPro(t *testing.T) billing.Subscription {
	t.Helper()
	s := mustNew(t, pro, d(2026, 1, 1, 0))
	s, _ = s.Evaluate(d(2026, 1, 1, 0), billing.DefaultPolicy())
	s, _, err := s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUpgrade_ProratedAndOnlyEffectiveOncePaid(t *testing.T) {
	pol := billing.DefaultPolicy()
	s := paidPro(t)
	now := d(2026, 1, 11, 0) // 10 jours utilisés, 21 restants sur 31

	s, inv, err := s.ChangePlan(now, business, billing.ChangeOptions{})
	if err != nil || inv == nil {
		t.Fatalf("%v %v", err, inv)
	}
	// crédit = 15000 × 21/31 = 10161,29 → 10161 ; reste dû = 30000 − 10161
	if inv.Amount != pay.XOF(19839) || inv.Reference != "sub_sub1_1_0" ||
		!inv.PeriodStart.Equal(now) || !inv.PeriodEnd.Equal(d(2026, 2, 11, 0)) || !strings.Contains(inv.Description, "10161") {
		t.Fatalf("change invoice: %+v", inv)
	}
	// rien n'a changé tant que ce n'est pas payé : l'abonné reste sur Pro
	if s.Plan.ID != "pro" || s.Epoch != 0 || s.Pending == nil || s.Pending.Unused != 10161 {
		t.Fatalf("must stay on the old plan until paid: %+v", s)
	}
	if !s.PaidThrough().Equal(d(2026, 2, 1, 0)) || !s.HasAccess(now, pol) {
		t.Fatal("coverage unchanged while waiting")
	}
	if _, as := s.Evaluate(d(2026, 1, 12, 0), pol); len(as) != 0 {
		t.Fatalf("nothing to do yet: %v", types(as))
	}

	// mauvais montant refusé ; bon montant : nouvelle phase ancrée au moment du changement
	if _, _, err := s.ApplyPayment(inv.Reference, pay.XOF(30000)); !errors.Is(err, billing.ErrAmountMismatch) {
		t.Fatalf("must charge the prorated amount only: %v", err)
	}
	p, applied, err := s.ApplyPayment(inv.Reference, pay.XOF(19839))
	if err != nil || !applied {
		t.Fatalf("%v %v", err, applied)
	}
	if p.Plan.ID != "business" || p.Epoch != 1 || !p.Anchor.Equal(now) || p.PaidPeriods != 1 || p.Pending != nil ||
		p.Credit != 0 || p.Status != billing.StatusActive || !p.PaidThrough().Equal(d(2026, 2, 11, 0)) {
		t.Fatalf("after payment: %+v", p)
	}
	// rejeux : même facture, ou facture de l'ancienne phase → sans effet
	for _, ref := range []string{inv.Reference, "sub_sub1_0_0"} {
		if p2, applied, err := p.ApplyPayment(ref, pay.XOF(19839)); err != nil || applied || p2.PaidPeriods != 1 {
			t.Fatalf("replay of %s: %v %v", ref, err, applied)
		}
	}
	// et le renouvellement suivant est au nouveau prix, sur le nouveau calendrier
	_, as := p.Evaluate(d(2026, 2, 8, 0), pol)
	if len(as) != 1 || as[0].Invoice.Reference != "sub_sub1_1_1" || as[0].Invoice.Amount != pay.XOF(30000) ||
		!as[0].Invoice.PeriodEnd.Equal(d(2026, 3, 11, 0)) {
		t.Fatalf("renewal after upgrade: %+v", as)
	}
}

func TestUpgrade_UnpaidChangeExpires_LatePaymentIsNeverSilentlyDropped(t *testing.T) {
	pol := billing.DefaultPolicy()
	s, inv, _ := paidPro(t).ChangePlan(d(2026, 1, 11, 0), business, billing.ChangeOptions{})

	if _, _, err := s.ChangePlan(d(2026, 1, 11, 1), basic, billing.ChangeOptions{}); !errors.Is(err, billing.ErrChangePending) {
		t.Fatalf("a second change while one awaits payment: %v", err)
	}
	s, as := s.Evaluate(d(2026, 1, 13, 0), pol) // 48 h plus tard
	if len(as) != 1 || as[0].Type != billing.ActionChangeExpired || as[0].Invoice.Reference != inv.Reference || s.Pending != nil || s.Plan.ID != "pro" {
		t.Fatalf("expiry: %v %+v", types(as), s)
	}
	if _, as = s.Evaluate(d(2026, 1, 13, 0), pol); len(as) != 0 {
		t.Fatalf("idempotent: %v", types(as))
	}
	// le client paie quand même : on le sait, on ne perd pas l'argent en silence
	if _, _, err := s.ApplyPayment(inv.Reference, pay.XOF(19839)); !errors.Is(err, billing.ErrNoPendingChange) {
		t.Fatalf("late payment for an abandoned change: %v", err)
	}
	// l'abonné peut refaire le changement
	if _, inv2, err := s.ChangePlan(d(2026, 1, 14, 0), business, billing.ChangeOptions{}); err != nil || inv2 == nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestDowngradeImmediate_CreditCoversEverythingAndCarriesOver(t *testing.T) {
	pol := billing.DefaultPolicy()
	now := d(2026, 1, 11, 0)
	s, inv, err := paidPro(t).ChangePlan(now, basic, billing.ChangeOptions{Timing: billing.TimingImmediate})
	if err != nil || inv != nil {
		t.Fatalf("credit 10161 ≥ 5000: no payment needed: %v %v", err, inv)
	}
	if s.Plan.ID != "basic" || s.Epoch != 1 || s.Credit != 5161 || s.Pending != nil || !s.PaidThrough().Equal(d(2026, 2, 11, 0)) {
		t.Fatalf("applied right away: %+v", s)
	}
	// le surplus de crédit règle les prochaines factures
	s, as := s.Evaluate(d(2026, 2, 8, 0), pol)
	if len(as) != 1 || as[0].Type != billing.ActionPaidByCredit || as[0].Invoice.Amount.Amount != 0 || s.Credit != 161 ||
		s.PaidPeriods != 2 || !s.PaidThrough().Equal(d(2026, 3, 11, 0)) {
		t.Fatalf("paid by credit: %v %+v", types(as), s)
	}
	if _, as = s.Evaluate(d(2026, 2, 8, 0), pol); len(as) != 0 {
		t.Fatalf("idempotent: %v", types(as))
	}
	// puis une facture nette du reliquat
	s, as = s.Evaluate(d(2026, 3, 8, 0), pol)
	if len(as) != 1 || as[0].Type != billing.ActionIssueInvoice || as[0].Invoice.Amount != pay.XOF(4839) || as[0].Invoice.Reference != "sub_sub1_1_2" {
		t.Fatalf("net invoice: %+v", as)
	}
	if _, _, err := s.ApplyPayment("sub_sub1_1_2", pay.XOF(5000)); !errors.Is(err, billing.ErrAmountMismatch) {
		t.Fatalf("must charge the net amount: %v", err)
	}
	s, _, err = s.ApplyPayment("sub_sub1_1_2", pay.XOF(4839))
	if err != nil || s.Credit != 0 {
		t.Fatalf("credit consumed: %v %+v", err, s)
	}
}

func TestAutoTiming(t *testing.T) {
	now := d(2026, 1, 11, 0)
	up, inv, err := paidPro(t).ChangePlan(now, business, billing.ChangeOptions{}) // plus cher par jour
	if err != nil || inv == nil || up.Pending == nil || up.Pending.Scheduled {
		t.Fatalf("upgrade must be immediate: %v %+v", err, up.Pending)
	}
	down, inv, err := paidPro(t).ChangePlan(now, basic, billing.ChangeOptions{})
	if err != nil || inv != nil || down.Pending == nil || !down.Pending.Scheduled || !down.Pending.At.Equal(d(2026, 2, 1, 0)) {
		t.Fatalf("downgrade must be scheduled at period end: %v %+v", err, down.Pending)
	}
	// annuel : 150000/365 ≈ 411 F par jour < 15000/30 = 500 F par jour → c'est une baisse
	yr, inv, err := paidPro(t).ChangePlan(now, annual, billing.ChangeOptions{})
	if err != nil || inv != nil || !yr.Pending.Scheduled {
		t.Fatalf("monthly→annual is cheaper per day: %v %+v", err, yr.Pending)
	}
	// forcé en immédiat : le calendrier devient annuel
	yi, inv, err := paidPro(t).ChangePlan(now, annual, billing.ChangeOptions{Timing: billing.TimingImmediate})
	if err != nil || inv == nil || inv.Amount != pay.XOF(150000-10161) || !inv.PeriodEnd.Equal(d(2027, 1, 11, 0)) {
		t.Fatalf("immediate monthly→annual: %v %+v", err, inv)
	}
	yi, _, _ = yi.ApplyPayment(inv.Reference, inv.Amount)
	if !yi.PaidThrough().Equal(d(2027, 1, 11, 0)) {
		t.Fatalf("annual coverage: %v", yi.PaidThrough())
	}
}

func TestScheduledChange_SwitchesAtPeriodEnd_WithoutAccessGap(t *testing.T) {
	pol := billing.DefaultPolicy()
	s, inv, err := paidPro(t).ChangePlan(d(2026, 1, 11, 0), basic, billing.ChangeOptions{})
	if err != nil || inv != nil {
		t.Fatal(err)
	}
	// pas de prorata, pas de facture, l'abonné garde Pro jusqu'au bout
	if s.Plan.ID != "pro" || s.Credit != 0 || s.Pending.Unused != 0 {
		t.Fatalf("%+v", s)
	}
	if s2, as := s.Evaluate(d(2026, 1, 28, 0), pol); len(as) != 0 || s2.Plan.ID != "pro" {
		t.Fatalf("too early: %v", types(as))
	}

	// 3 jours avant l'échéance : la nouvelle phase démarre, première facture au nouveau prix
	s, as := s.Evaluate(d(2026, 1, 29, 0), pol)
	if len(as) != 1 || as[0].Type != billing.ActionIssueInvoice || as[0].Invoice.Reference != "sub_sub1_1_0" ||
		as[0].Invoice.Amount != pay.XOF(5000) || !as[0].Invoice.PeriodStart.Equal(d(2026, 2, 1, 0)) || !as[0].Invoice.PeriodEnd.Equal(d(2026, 3, 1, 0)) {
		t.Fatalf("switch invoice: %+v", as)
	}
	if s.Plan.ID != "basic" || s.Epoch != 1 || s.Pending != nil || !s.Carry.Equal(d(2026, 2, 1, 0)) || s.Status != billing.StatusActive {
		t.Fatalf("new phase: %+v", s)
	}
	if !s.HasAccess(d(2026, 1, 30, 0), pol) || !s.PaidThrough().Equal(d(2026, 2, 1, 0)) {
		t.Fatal("no access gap while the new phase waits for its first payment")
	}
	if _, as = s.Evaluate(d(2026, 1, 29, 0), pol); len(as) != 0 {
		t.Fatalf("idempotent: %v", types(as))
	}

	// payé avant l'échéance : la couverture court jusqu'au 1er mars
	paid, applied, err := s.ApplyPayment("sub_sub1_1_0", pay.XOF(5000))
	if err != nil || !applied || !paid.PaidThrough().Equal(d(2026, 3, 1, 0)) {
		t.Fatalf("%v %v %v", err, applied, paid.PaidThrough())
	}
	if p2, applied, _ := paid.ApplyPayment("sub_sub1_0_0", pay.XOF(15000)); applied || p2.PaidPeriods != 1 {
		t.Fatal("old-phase replay must be ignored")
	}

	// non payé : relance à l'échéance comme pour n'importe quelle période
	late, as := s.Evaluate(d(2026, 2, 1, 0), pol)
	if late.Status != billing.StatusPastDue || len(as) != 1 || as[0].Type != billing.ActionSendReminder || as[0].Invoice.Reference != "sub_sub1_1_0" {
		t.Fatalf("dunning after a switch: %v %v", late.Status, types(as))
	}
}

func TestScheduledChange_ReplaceCancelAndCancellation(t *testing.T) {
	pol := billing.DefaultPolicy()
	s, _, _ := paidPro(t).ChangePlan(d(2026, 1, 11, 0), basic, billing.ChangeOptions{})
	s, _, err := s.ChangePlan(d(2026, 1, 12, 0), annual, billing.ChangeOptions{}) // remplace la programmation
	if err != nil || s.Pending.To.ID != "annual" {
		t.Fatalf("a scheduled change can be replaced: %v %+v", err, s.Pending)
	}
	if c := s.CancelPendingChange(); c.Pending != nil {
		t.Fatal("cancel pending")
	}
	// l'annulation de l'abonnement l'emporte : plus de phase, plus de facture
	c := s.Cancel(d(2026, 1, 15, 0), true)
	if c.Pending != nil || !c.CancelAtPeriodEnd {
		t.Fatalf("%+v", c)
	}
	if _, as := c.Evaluate(d(2026, 1, 30, 0), pol); len(as) != 0 {
		t.Fatalf("no invoice after cancel: %v", types(as))
	}
}

func TestChangePlan_Refusals(t *testing.T) {
	pol := billing.DefaultPolicy()
	now := d(2026, 1, 11, 0)
	eur := billing.Plan{ID: "eur", Name: "EUR", Price: pay.EUR(2000), Interval: billing.Month}
	check := func(name string, s billing.Subscription, to billing.Plan, want error) {
		t.Helper()
		if _, _, err := s.ChangePlan(now, to, billing.ChangeOptions{}); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
	}
	check("same plan", paidPro(t), pro, billing.ErrSamePlan)
	check("currency", paidPro(t), eur, billing.ErrCurrencyChange)
	if _, _, err := paidPro(t).ChangePlan(now, billing.Plan{ID: "x"}, billing.ChangeOptions{}); err == nil {
		t.Error("an invalid plan must be rejected")
	}

	inc := mustNew(t, pro, d(2026, 1, 1, 0))
	inc, _ = inc.Evaluate(d(2026, 1, 1, 0), pol)
	check("never paid", inc, business, billing.ErrInvoiceOutstanding)

	// une facture de renouvellement est en attente
	out, _ := paidPro(t).Evaluate(d(2026, 1, 29, 0), pol)
	check("renewal invoice outstanding", out, business, billing.ErrInvoiceOutstanding)

	// couverture terminée mais Evaluate pas encore passé
	late := paidPro(t)
	if _, _, err := late.ChangePlan(d(2026, 2, 5, 0), business, billing.ChangeOptions{}); !errors.Is(err, billing.ErrNotChangeable) {
		t.Errorf("coverage over: %v", err)
	}
	check("cancellation scheduled", paidPro(t).Cancel(now, true), business, billing.ErrNotChangeable)

	expired, _ := paidPro(t).Evaluate(d(2026, 3, 1, 0), pol)
	check("expired", expired, business, billing.ErrInvoiceOutstanding) // facture jamais payée
}

func TestChangePlan_DuringTrialJustSwapsThePlan(t *testing.T) {
	pol := billing.DefaultPolicy()
	trial := pro
	trial.TrialDays = 14
	s := mustNew(t, trial, d(2026, 3, 1, 0))
	s, inv, err := s.ChangePlan(d(2026, 3, 5, 0), business, billing.ChangeOptions{})
	if err != nil || inv != nil || s.Plan.ID != "business" || s.Status != billing.StatusTrialing || !s.TrialEnd.Equal(d(2026, 3, 15, 0)) {
		t.Fatalf("%v %+v", err, s)
	}
	_, as := s.Evaluate(d(2026, 3, 12, 0), pol)
	if len(as) != 1 || as[0].Invoice.Amount != pay.XOF(30000) {
		t.Fatalf("the first invoice uses the new plan: %+v", as)
	}
	// la facture de l'essai est déjà émise : on ne change plus (elle serait au mauvais prix)
	s, _ = s.Evaluate(d(2026, 3, 12, 0), pol)
	if _, _, err := s.ChangePlan(d(2026, 3, 13, 0), basic, billing.ChangeOptions{}); !errors.Is(err, billing.ErrInvoiceOutstanding) {
		t.Fatalf("%v", err)
	}
}

func TestProration_Boundaries(t *testing.T) {
	due := func(now time.Time, o billing.ChangeOptions) int64 {
		t.Helper()
		_, inv, err := paidPro(t).ChangePlan(now, business, billing.ChangeOptions{Timing: billing.TimingImmediate, NoProration: o.NoProration})
		if err != nil || inv == nil {
			t.Fatalf("%v", err)
		}
		return inv.Amount.Amount
	}
	if got := due(d(2026, 1, 1, 0), billing.ChangeOptions{}); got != 15000 {
		t.Errorf("change on the first instant: whole old period credited, due 15000, got %d", got)
	}
	if got := due(time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC), billing.ChangeOptions{}); got != 30000 {
		t.Errorf("one second left: credit rounds to 0, got %d", got)
	}
	if got := due(d(2026, 1, 11, 0), billing.ChangeOptions{NoProration: true}); got != 30000 {
		t.Errorf("no proration: full price, got %d", got)
	}
	if got := due(d(2026, 1, 16, 12), billing.ChangeOptions{}); got != 30000-7500 { // pile la moitié de la période : 15,5 jours sur 31
		t.Errorf("half period → half credit, got %d", got)
	}

	// montants énormes : pas de débordement, crédit entre 0 et le prix
	bigPro := plan("bigpro", 9_000_000_000_000_000, billing.Month)
	bigBiz := plan("bigbiz", 18_000_000_000_000_000, billing.Month)
	s := mustNew(t, bigPro, d(2026, 1, 1, 0))
	s, _ = s.Evaluate(d(2026, 1, 1, 0), billing.DefaultPolicy())
	s, _, err := s.ApplyPayment("sub_sub1_0_0", bigPro.Price)
	if err != nil {
		t.Fatal(err)
	}
	_, inv, err := s.ChangePlan(d(2026, 1, 11, 0), bigBiz, billing.ChangeOptions{})
	if err != nil || inv == nil || inv.Amount.Amount <= 0 || inv.Amount.Amount >= bigBiz.Price.Amount {
		t.Fatalf("huge amounts: %v %+v", err, inv)
	}
	credit := bigBiz.Price.Amount - inv.Amount.Amount
	if want := int64(float64(bigPro.Price.Amount) * 21 / 31); credit < want-1e9 || credit > want+1e9 {
		t.Fatalf("credit %d too far from %d", credit, want)
	}
}

func TestCreditOnRegularRenewal(t *testing.T) {
	pol := billing.DefaultPolicy()
	s := paidPro(t)
	s.Credit = 3000
	s, as := s.Evaluate(d(2026, 1, 29, 0), pol)
	if len(as) != 1 || as[0].Invoice.Amount != pay.XOF(12000) || !strings.Contains(as[0].Invoice.Description, "crédit") {
		t.Fatalf("%+v", as)
	}
	if _, _, err := s.ApplyPayment(as[0].Invoice.Reference, pay.XOF(15000)); !errors.Is(err, billing.ErrAmountMismatch) {
		t.Fatalf("paying the gross price when a credit applies: %v", err)
	}
	s, _, err := s.ApplyPayment(as[0].Invoice.Reference, pay.XOF(12000))
	if err != nil || s.Credit != 0 || s.PaidPeriods != 2 {
		t.Fatalf("%v %+v", err, s)
	}
}

func TestImmediateChange_CancelClearsIt(t *testing.T) {
	s, inv, _ := paidPro(t).ChangePlan(d(2026, 1, 11, 0), business, billing.ChangeOptions{})
	c := s.Cancel(d(2026, 1, 12, 0), false)
	if c.Pending != nil || c.Status != billing.StatusCanceled {
		t.Fatalf("%+v", c)
	}
	if _, _, err := c.ApplyPayment(inv.Reference, inv.Amount); !errors.Is(err, billing.ErrNoPendingChange) {
		t.Fatalf("payment after cancellation must surface, not vanish: %v", err)
	}
}
