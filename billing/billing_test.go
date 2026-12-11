package billing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/billing"
)

func d(y int, m time.Month, day, h int) time.Time { return time.Date(y, m, day, h, 0, 0, 0, time.UTC) }

func monthly() billing.Plan {
	return billing.Plan{ID: "pro", Name: "Pro", Price: pay.XOF(15000), Interval: billing.Month}
}

func mustNew(t *testing.T, plan billing.Plan, start time.Time) billing.Subscription {
	t.Helper()
	s, err := billing.New("sub1", "cus1", plan, start)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func types(as []billing.Action) []billing.ActionType {
	var out []billing.ActionType
	for _, a := range as {
		out = append(out, a.Type)
	}
	return out
}

func TestPeriods_AnchorNeverDrifts(t *testing.T) {
	s := mustNew(t, monthly(), d(2026, 1, 31, 10))
	want := []time.Time{d(2026, 1, 31, 10), d(2026, 2, 28, 10), d(2026, 3, 31, 10), d(2026, 4, 30, 10), d(2026, 5, 31, 10)}
	for i, w := range want {
		if got := s.PeriodStart(i); !got.Equal(w) {
			t.Errorf("PeriodStart(%d)=%v want %v", i, got, w)
		}
	}
	y := mustNew(t, billing.Plan{ID: "y", Price: pay.XOF(1), Interval: billing.Year}, d(2028, 2, 29, 0))
	if got := y.PeriodStart(1); !got.Equal(d(2029, 2, 28, 0)) {
		t.Errorf("leap year +1y = %v", got)
	}
	if got := y.PeriodStart(4); !got.Equal(d(2032, 2, 29, 0)) {
		t.Errorf("leap year +4y must come back to Feb 29: %v", got)
	}
	w := mustNew(t, billing.Plan{ID: "w", Price: pay.XOF(1), Interval: billing.Week, Every: 2}, d(2026, 1, 1, 0))
	if got := w.PeriodStart(1); !got.Equal(d(2026, 1, 15, 0)) {
		t.Errorf("every 2 weeks: %v", got)
	}
}

func TestReference_RoundTrip(t *testing.T) {
	for _, id := range []string{"sub1", "01HZX3", "abc_1", "a-b_c"} {
		ref := billing.Reference(id, 2, 14)
		gotID, e, n, ok := billing.ParseReference(ref)
		if !ok || gotID != id || e != 2 || n != 14 {
			t.Errorf("%q → %q %d %d %v", ref, gotID, e, n, ok)
		}
	}
	for _, bad := range []string{"order-1", "sub_x", "sub_x_1", "sub__1_2", "sub_x_a_b", "sub_x_-1_2"} {
		if _, _, _, ok := billing.ParseReference(bad); ok {
			t.Errorf("%q must not parse", bad)
		}
	}
}

func TestLifecycle_NoTrial(t *testing.T) {
	pol := billing.DefaultPolicy()
	start := d(2026, 1, 31, 10)
	s := mustNew(t, monthly(), start)
	if s.Status != billing.StatusIncomplete {
		t.Fatal(s.Status)
	}

	// première facture immédiate, une seule fois
	s, as := s.Evaluate(start, pol)
	if len(as) != 1 || as[0].Type != billing.ActionIssueInvoice || as[0].Invoice.Reference != "sub_sub1_0_0" ||
		as[0].Invoice.Amount != pay.XOF(15000) || !as[0].Invoice.PeriodEnd.Equal(d(2026, 2, 28, 10)) {
		t.Fatalf("first invoice: %+v", as)
	}
	if _, as = s.Evaluate(start, pol); len(as) != 0 {
		t.Fatalf("Evaluate must be idempotent: %v", types(as))
	}
	if s.HasAccess(start, pol) {
		t.Fatal("no access before the first payment")
	}

	// paiement : actif jusqu'au 28 février
	s, applied, err := s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000))
	if err != nil || !applied || s.Status != billing.StatusActive || !s.PaidThrough().Equal(d(2026, 2, 28, 10)) {
		t.Fatalf("%v %v %+v", err, applied, s)
	}
	// webhook rejoué : sans effet
	if s2, applied, err := s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000)); err != nil || applied || s2.PaidPeriods != 1 {
		t.Fatalf("replay must be a no-op: %v %v %+v", err, applied, s2)
	}

	// facture suivante : 3 jours avant l'échéance (25 février 10h), une seule fois
	if s, as = s.Evaluate(d(2026, 2, 25, 9), pol); len(as) != 0 {
		t.Fatalf("too early: %v", types(as))
	}
	s, as = s.Evaluate(d(2026, 2, 25, 10), pol)
	if len(as) != 1 || as[0].Invoice.Reference != "sub_sub1_0_1" || !as[0].Invoice.PeriodEnd.Equal(d(2026, 3, 31, 10)) {
		t.Fatalf("renewal invoice: %+v", as)
	}
	if _, as = s.Evaluate(d(2026, 2, 26, 10), pol); len(as) != 0 {
		t.Fatalf("invoice must be issued once: %v", types(as))
	}
	s, _, err = s.ApplyPayment("sub_sub1_0_1", pay.XOF(15000))
	if err != nil || !s.PaidThrough().Equal(d(2026, 3, 31, 10)) {
		t.Fatalf("%v %v", err, s.PaidThrough())
	}
}

func TestApplyPayment_Guards(t *testing.T) {
	s := mustNew(t, monthly(), d(2026, 1, 1, 0))
	if _, _, err := s.ApplyPayment("sub_other_0_0", pay.XOF(15000)); !errors.Is(err, billing.ErrWrongSubscription) {
		t.Fatalf("other subscription: %v", err)
	}
	if _, _, err := s.ApplyPayment("order-1", pay.XOF(15000)); !errors.Is(err, billing.ErrWrongSubscription) {
		t.Fatalf("not a subscription ref: %v", err)
	}
	if _, _, err := s.ApplyPayment("sub_sub1_0_0", pay.XOF(1)); !errors.Is(err, billing.ErrAmountMismatch) {
		t.Fatalf("amount mismatch: %v", err)
	}
	if _, _, err := s.ApplyPayment("sub_sub1_0_2", pay.XOF(15000)); !errors.Is(err, billing.ErrOutOfOrder) {
		t.Fatalf("out of order: %v", err)
	}
}

func TestDunning_RemindersGraceAndExpiry(t *testing.T) {
	pol := billing.DefaultPolicy()
	s := mustNew(t, monthly(), d(2026, 1, 1, 0))
	s, _ = s.Evaluate(d(2026, 1, 1, 0), pol)
	s, _, _ = s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000)) // payé jusqu'au 1er février
	due := d(2026, 2, 1, 0)
	s, _ = s.Evaluate(due.Add(-3*24*time.Hour), pol) // facture p1 émise

	// échéance : past_due + relance 1 ; le même instant ne relance pas deux fois
	s, as := s.Evaluate(due, pol)
	if s.Status != billing.StatusPastDue || len(as) != 1 || as[0].Type != billing.ActionSendReminder || as[0].Invoice.Reference != "sub_sub1_0_1" {
		t.Fatalf("at due: %v %v", s.Status, types(as))
	}
	if _, as = s.Evaluate(due, pol); len(as) != 0 {
		t.Fatalf("no double reminder: %v", types(as))
	}
	if !s.HasAccess(due.Add(24*time.Hour), pol) {
		t.Fatal("access during grace")
	}
	if s.HasAccess(due.Add(24*time.Hour), billing.Policy{Grace: 7 * 24 * time.Hour, InvoiceLead: time.Hour}) {
		t.Fatal("no access during grace when the policy says so")
	}

	s, as = s.Evaluate(due.Add(48*time.Hour), pol)
	if len(as) != 1 || as[0].Type != billing.ActionSendReminder {
		t.Fatalf("reminder 2: %v", types(as))
	}
	s, as = s.Evaluate(due.Add(120*time.Hour), pol)
	if len(as) != 1 || as[0].Type != billing.ActionSendReminder {
		t.Fatalf("reminder 3: %v", types(as))
	}
	if _, as = s.Evaluate(due.Add(130*time.Hour), pol); len(as) != 0 {
		t.Fatalf("no more reminders: %v", types(as))
	}

	// fin de grâce : expiration, une seule fois, puis plus d'accès
	s, as = s.Evaluate(due.Add(7*24*time.Hour), pol)
	if s.Status != billing.StatusExpired || len(as) != 1 || as[0].Type != billing.ActionExpire {
		t.Fatalf("expiry: %v %v", s.Status, types(as))
	}
	if _, as = s.Evaluate(due.Add(30*24*time.Hour), pol); len(as) != 0 {
		t.Fatalf("terminal state emits nothing: %v", types(as))
	}
	if s.HasAccess(due.Add(8*24*time.Hour), pol) {
		t.Fatal("no access once expired")
	}
}

func TestDunning_CronWasDown(t *testing.T) {
	pol := billing.DefaultPolicy()
	s := mustNew(t, monthly(), d(2026, 1, 1, 0))
	s, _ = s.Evaluate(d(2026, 1, 1, 0), pol)
	s, _, _ = s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000))
	// le cron n'a pas tourné pendant 3 jours après l'échéance : on rattrape facture + une relance
	s, as := s.Evaluate(d(2026, 2, 4, 0), pol)
	if got := types(as); len(got) != 2 || got[0] != billing.ActionIssueInvoice || got[1] != billing.ActionSendReminder {
		t.Fatalf("catch-up: %v", got)
	}
	if s.Status != billing.StatusPastDue {
		t.Fatal(s.Status)
	}
}

func TestTrial(t *testing.T) {
	pol := billing.DefaultPolicy()
	plan := monthly()
	plan.TrialDays = 14
	start := d(2026, 3, 1, 0)
	s := mustNew(t, plan, start)
	trialEnd := d(2026, 3, 15, 0)
	if s.Status != billing.StatusTrialing || !s.TrialEnd.Equal(trialEnd) || !s.Anchor.Equal(trialEnd) {
		t.Fatalf("%+v", s)
	}
	if !s.HasAccess(start, pol) || !s.HasAccess(trialEnd.Add(-time.Second), pol) {
		t.Fatal("access during trial")
	}
	if _, as := s.Evaluate(trialEnd.Add(-4*24*time.Hour), pol); len(as) != 0 {
		t.Fatalf("too early: %v", types(as))
	}
	s, as := s.Evaluate(trialEnd.Add(-3*24*time.Hour), pol)
	if len(as) != 1 || as[0].Invoice.Reference != "sub_sub1_0_0" || !as[0].Invoice.PeriodStart.Equal(trialEnd) {
		t.Fatalf("first invoice before trial end: %+v", as)
	}
	// l'essai finit sans paiement : past_due + relance, accès coupé (rien n'a jamais été payé)
	s, as = s.Evaluate(trialEnd, pol)
	if s.Status != billing.StatusPastDue || len(as) != 1 || as[0].Type != billing.ActionSendReminder {
		t.Fatalf("after trial: %v %v", s.Status, types(as))
	}
	if s.HasAccess(trialEnd.Add(time.Hour), pol) {
		t.Fatal("no access after an unpaid trial")
	}
	// payé pendant la grâce : actif, période 0 = à partir de la fin d'essai (pas de période gratuite en plus)
	s, _, err := s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000))
	if err != nil || s.Status != billing.StatusActive || !s.PaidThrough().Equal(d(2026, 4, 15, 0)) {
		t.Fatalf("%v %+v", err, s)
	}
	// essai jamais converti : expire après la grâce
	u := mustNew(t, plan, start)
	u, _ = u.Evaluate(trialEnd, pol)
	u, as = u.Evaluate(trialEnd.Add(7*24*time.Hour), pol)
	if u.Status != billing.StatusExpired || as[len(as)-1].Type != billing.ActionExpire {
		t.Fatalf("unconverted trial: %v %v", u.Status, types(as))
	}
}

func TestIncompleteExpires(t *testing.T) {
	pol := billing.DefaultPolicy()
	start := d(2026, 1, 1, 0)
	s, _ := mustNew(t, monthly(), start).Evaluate(start, pol)
	if s, as := s.Evaluate(start.Add(47*time.Hour), pol); len(as) != 0 || s.Status != billing.StatusIncomplete {
		t.Fatalf("within TTL: %v %v", s.Status, types(as))
	}
	s, as := s.Evaluate(start.Add(48*time.Hour), pol)
	if s.Status != billing.StatusExpired || len(as) != 1 || as[0].Type != billing.ActionExpire {
		t.Fatalf("after TTL: %v %v", s.Status, types(as))
	}
}

func TestCancel(t *testing.T) {
	pol := billing.DefaultPolicy()
	start := d(2026, 1, 1, 0)
	s := mustNew(t, monthly(), start)
	s, _ = s.Evaluate(start, pol)
	s, _, _ = s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000)) // jusqu'au 1er février

	// annulation en fin de période : accès conservé, plus aucune facture
	c := s.Cancel(d(2026, 1, 10, 0), true)
	if !c.CancelAtPeriodEnd || c.Status != billing.StatusActive || !c.HasAccess(d(2026, 1, 31, 0), pol) {
		t.Fatalf("%+v", c)
	}
	if _, as := c.Evaluate(d(2026, 1, 30, 0), pol); len(as) != 0 {
		t.Fatalf("no renewal invoice after cancel: %v", types(as))
	}
	c, as := c.Evaluate(d(2026, 2, 1, 0), pol)
	if c.Status != billing.StatusCanceled || len(as) != 0 || c.HasAccess(d(2026, 2, 1, 0), pol) {
		t.Fatalf("at period end: %v %v", c.Status, types(as))
	}

	// annulation immédiate
	i := s.Cancel(d(2026, 1, 10, 0), false)
	if i.Status != billing.StatusCanceled || i.HasAccess(d(2026, 1, 11, 0), pol) {
		t.Fatalf("%+v", i)
	}
}

func TestLatePaymentNeverLost(t *testing.T) {
	pol := billing.DefaultPolicy()
	start := d(2026, 1, 1, 0)
	s := mustNew(t, monthly(), start)
	s, _ = s.Evaluate(start, pol)
	s, _ = s.Evaluate(start.Add(48*time.Hour), pol) // expiré faute de paiement
	if s.Status != billing.StatusExpired {
		t.Fatal(s.Status)
	}

	// le client paie quand même l'ancienne facture : l'app ne doit jamais l'ignorer
	if _, _, err := s.ApplyPayment("sub_sub1_0_0", pay.XOF(15000)); !errors.Is(err, billing.ErrExpired) {
		t.Fatalf("want ErrExpired: %v", err)
	}
	now := d(2026, 1, 10, 12)
	r, err := s.ApplyLatePayment(now, pay.XOF(15000))
	if err != nil || r.Status != billing.StatusActive || r.Epoch != 1 || !r.PaidThrough().Equal(d(2026, 2, 10, 12)) {
		t.Fatalf("%v %+v", err, r)
	}
	if !r.HasAccess(now.Add(time.Hour), pol) {
		t.Fatal("access restored")
	}
	// nouvelles factures sous la nouvelle epoch ; le rejeu de l'ancienne est sans effet
	if got := r.InvoiceFor(1).Reference; got != "sub_sub1_1_1" {
		t.Fatalf("new epoch reference: %s", got)
	}
	if r2, applied, err := r.ApplyPayment("sub_sub1_0_0", pay.XOF(15000)); err != nil || applied || r2.PaidPeriods != 1 {
		t.Fatalf("old epoch replay: %v %v %+v", err, applied, r2)
	}
	if _, err := s.ApplyLatePayment(now, pay.XOF(1)); !errors.Is(err, billing.ErrAmountMismatch) {
		t.Fatalf("late payment amount check: %v", err)
	}
}

type fakeCreator struct{ got pay.CheckoutRequest }

func (f *fakeCreator) CreateCheckout(_ context.Context, r pay.CheckoutRequest) (*pay.Checkout, error) {
	f.got = r
	return &pay.Checkout{Provider: "wave", ID: "cos-1", URL: "https://pay.wave.com/c/cos-1"}, nil
}

func TestCharge(t *testing.T) {
	s := mustNew(t, monthly(), d(2026, 1, 1, 0))
	_, as := s.Evaluate(d(2026, 1, 1, 0), billing.DefaultPolicy())
	f := &fakeCreator{}
	co, err := billing.Charge(context.Background(), f, as[0].Invoice, billing.ChargeOptions{
		SuccessURL: "https://app/ok", CancelURL: "https://app/ko", CustomerEmail: "a@b.sn",
	})
	if err != nil || co.URL == "" {
		t.Fatal(err)
	}
	g := f.got
	if g.Reference != "sub_sub1_0_0" || g.Amount != pay.XOF(15000) || g.IdempotencyKey != "sub_sub1_0_0" ||
		g.Metadata["subscription_id"] != "sub1" || g.CustomerEmail != "a@b.sn" || g.Description == "" {
		t.Fatalf("%+v", g)
	}
	if err := g.Validate(); err != nil {
		t.Fatalf("the checkout request must be valid: %v", err)
	}
}

func TestPlanValidation(t *testing.T) {
	for name, p := range map[string]billing.Plan{
		"no id":       {Price: pay.XOF(1), Interval: billing.Month},
		"no price":    {ID: "x", Interval: billing.Month},
		"bad period":  {ID: "x", Price: pay.XOF(1), Interval: "decade"},
		"neg trial":   {ID: "x", Price: pay.XOF(1), Interval: billing.Month, TrialDays: -1},
		"no currency": {ID: "x", Price: pay.Money{Amount: 1}, Interval: billing.Month},
	} {
		if _, err := billing.New("s", "c", p, time.Now()); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

// Des UUID v7 (36 caractères, avec tirets) servent d'identifiants : ils entrent dans les références de facture,
// qui doivent rester décodables et sous la plus petite limite des providers (clé d'idempotence Adyen : 64 caractères).
func TestReference_WithUUIDv7IDs(t *testing.T) {
	const subID = "0193f5c8-7b2a-7c3e-9d4f-1a2b3c4d5e6f"
	const customerID = "0193f5c8-9a10-7d21-8e3f-2b3c4d5e6f70"

	ref := billing.Reference(subID, 99, 9999) // pire cas réaliste : 99 phases, 9999 périodes
	id, epoch, period, ok := billing.ParseReference(ref)
	if !ok || id != subID || epoch != 99 || period != 9999 {
		t.Fatalf("round trip: %q → %q %d %d %v", ref, id, epoch, period, ok)
	}
	if len(ref) > 64 {
		t.Fatalf("reference %q is %d chars: it would exceed Adyen's 64-char idempotency key", ref, len(ref))
	}

	// cycle complet avec ces identifiants : facture, paiement, renouvellement
	s, err := billing.New(subID, customerID, monthly(), d(2026, 1, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	s, as := s.Evaluate(d(2026, 1, 1, 0), billing.DefaultPolicy())
	if len(as) != 1 || as[0].Invoice.Reference != "sub_"+subID+"_0_0" {
		t.Fatalf("%+v", as)
	}
	s, applied, err := s.ApplyPayment(as[0].Invoice.Reference, as[0].Invoice.Amount)
	if err != nil || !applied {
		t.Fatalf("%v %v", err, applied)
	}
	if _, _, err := s.ApplyPayment("sub_0193f5c8-0000-7000-8000-000000000000_0_1", pay.XOF(15000)); !errors.Is(err, billing.ErrWrongSubscription) {
		t.Fatalf("another subscription's UUID must be rejected: %v", err)
	}
}
