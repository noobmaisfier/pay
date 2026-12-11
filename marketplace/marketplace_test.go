package marketplace_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/noobmaisfier/pay"
	mp "github.com/noobmaisfier/pay/marketplace"
)

// ---- commission ------------------------------------------------------------

func TestRuleFee(t *testing.T) {
	cases := []struct {
		r     mp.Rule
		gross int64
		want  int64
	}{
		{mp.Rule{Rate: 1000}, 10000, 1000}, // 10 %
		{mp.Rule{Rate: 1000}, 10005, 1001}, // 1000,5 → arrondi au plus proche (haut)
		{mp.Rule{Rate: 1000}, 10004, 1000}, // 1000,4 → bas
		{mp.Rule{Rate: 250, Fixed: 100}, 10000, 350},
		{mp.Rule{Rate: 100, Min: 500}, 10000, 500}, // 100 < min
		{mp.Rule{Rate: 5000, Max: 800}, 10000, 800},
		{mp.Rule{Rate: 9000, Fixed: 5000}, 1000, 1000}, // jamais plus que le brut
		{mp.Rule{Rate: 1000}, 0, 0},
		{mp.Rule{Rate: 1000}, 9_000_000_000_000_000, 900_000_000_000_000}, // pas de débordement
	}
	for _, tc := range cases {
		if got := tc.r.Fee(tc.gross); got != tc.want {
			t.Errorf("%+v.Fee(%d)=%d want %d", tc.r, tc.gross, got, tc.want)
		}
	}
}

func TestAllocate_SumsExactly(t *testing.T) {
	for total := int64(0); total < 400; total += 7 {
		for _, w := range [][]int64{{1, 1, 1}, {3, 5, 7}, {100, 1}, {1}, {0, 5, 5}, {33, 33, 34}} {
			got, err := mp.Allocate(total, w)
			if err != nil {
				t.Fatal(err)
			}
			var s int64
			for _, v := range got {
				if v < 0 {
					t.Fatalf("negative share %v", got)
				}
				s += v
			}
			if s != total {
				t.Fatalf("Allocate(%d,%v)=%v sums to %d", total, w, got, s)
			}
		}
	}
	if _, err := mp.Allocate(10, []int64{0, 0}); err == nil {
		t.Fatal("zero weights must fail")
	}
}

func order() mp.Order {
	return mp.Order{Reference: "order-1", Lines: []mp.Line{
		{SellerID: "s2", Amount: pay.XOF(6000)},
		{SellerID: "s1", Amount: pay.XOF(3000)},
		{SellerID: "s1", Amount: pay.XOF(1000)},
	}}
}

func rules(id string) mp.Rule { return mp.Rule{Rate: 1000, Fixed: 100} } // 10 % + 100 F par vendeur

func TestSplit_PerSellerAndInvariant(t *testing.T) {
	shares, err := mp.Split(order(), rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(shares) != 2 || shares[0].SellerID != "s1" || shares[1].SellerID != "s2" {
		t.Fatalf("stable order by seller: %+v", shares)
	}
	// s1 : brut 4000 (3000+1000 agrégés) → 400 + 100 fixe, une seule fois
	if s := shares[0]; s.Gross != pay.XOF(4000) || s.Fee != pay.XOF(500) || s.Net != pay.XOF(3500) {
		t.Fatalf("s1: %+v", s)
	}
	var total int64
	for _, s := range shares {
		if s.Fee.Amount+s.Net.Amount != s.Gross.Amount {
			t.Fatalf("fee+net must equal gross: %+v", s)
		}
		total += s.Gross.Amount
	}
	if total != 10000 {
		t.Fatalf("shares must cover the order, got %d", total)
	}
	bad := mp.Order{Reference: "o", Lines: []mp.Line{{SellerID: "a", Amount: pay.XOF(1)}, {SellerID: "b", Amount: pay.EUR(1)}}}
	if _, err := mp.Split(bad, rules); err == nil {
		t.Fatal("mixed currencies must fail")
	}
	if _, err := mp.Split(mp.Order{Reference: "o", Lines: []mp.Line{{Amount: pay.XOF(1)}}}, rules); err == nil {
		t.Fatal("line without seller must fail")
	}
}

// ---- Prepare ---------------------------------------------------------------

type base struct{ name string }

func (b base) Name() string { return b.name }
func (b base) CreateCheckout(context.Context, pay.CheckoutRequest) (*pay.Checkout, error) {
	return nil, nil
}
func (b base) GetPayment(context.Context, string) (*pay.Payment, error) { return nil, nil }
func (b base) ParseWebhook([]byte, http.Header) (*pay.Event, error)     { return nil, nil }

type nativeProv struct {
	base
	can bool
}

func (n nativeProv) CanSplit([]pay.Split) bool { return n.can }

type payoutProv struct {
	base
	calls *[]pay.PayoutRequest
	err   error
}

func (p payoutProv) Payout(_ context.Context, r pay.PayoutRequest) (*pay.Payout, error) {
	*p.calls = append(*p.calls, r)
	if p.err != nil {
		return nil, p.err
	}
	return &pay.Payout{Provider: p.name, ID: "tr-" + r.Reference, Amount: r.Amount, Status: pay.PayoutSucceeded}, nil
}
func (p payoutProv) GetPayout(context.Context, string) (*pay.Payout, error) { return nil, nil }

// both : provider natif ET payouter (comme Stripe), sans ambiguïté d'embedding.
type both struct {
	base
	can   bool
	calls *[]pay.PayoutRequest
}

func (b both) CanSplit([]pay.Split) bool { return b.can }
func (b both) Payout(_ context.Context, r pay.PayoutRequest) (*pay.Payout, error) {
	*b.calls = append(*b.calls, r)
	return &pay.Payout{Provider: b.name, ID: "tr-" + r.Reference, Amount: r.Amount, Status: pay.PayoutSucceeded}, nil
}
func (b both) GetPayout(context.Context, string) (*pay.Payout, error) { return nil, nil }

func sellers() map[string]mp.Seller {
	return map[string]mp.Seller{
		"s1": {ID: "s1", Rule: rules("s1"), Accounts: map[string]string{"stripe": "acct_1", "wave": "+221770000001", "paydunya": "770000001"}},
		"s2": {ID: "s2", Rule: rules("s2"), Accounts: map[string]string{"stripe": "acct_2", "wave": "+221770000002", "paydunya": "770000002"}},
	}
}

func TestPrepare_NativeWhenSupported(t *testing.T) {
	var calls []pay.PayoutRequest
	prov := both{base{"stripe"}, true, &calls}
	plan, err := mp.Prepare(order(), sellers(), prov, mp.Options{})
	if err != nil || plan.Mode != mp.ModeNative || len(plan.Transfers) != 0 {
		t.Fatalf("%v %+v", err, plan)
	}
	// 2 vendeurs + commission ; somme = total
	if len(plan.Splits) != 3 || plan.Splits[0].Account != "acct_1" || plan.Splits[2].Role != pay.SplitPlatform {
		t.Fatalf("splits: %+v", plan.Splits)
	}
	if err := pay.ValidateSplits(plan.Total, plan.Splits); err != nil {
		t.Fatal(err)
	}
	if plan.Splits[2].Amount != pay.XOF(500+700) { // commissions de s1 (400+100) et s2 (600+100)
		t.Fatalf("platform share: %+v", plan.Splits[2])
	}
}

func TestPrepare_FallsBackToAfterCharge(t *testing.T) {
	var calls []pay.PayoutRequest
	// Stripe ne sait pas splitter ces parts (plusieurs vendeurs) → transferts
	stripe := both{base{"stripe"}, false, &calls}
	plan, err := mp.Prepare(order(), sellers(), stripe, mp.Options{Description: "Commande order-1"})
	if err != nil || plan.Mode != mp.ModeAfterCharge || len(plan.Splits) != 0 || len(plan.Transfers) != 2 {
		t.Fatalf("%v %+v", err, plan)
	}
	tr := plan.Transfers[0]
	if tr.SellerID != "s1" || tr.Provider != "stripe" || tr.Request.Reference != "po:order-1:s1" ||
		tr.Request.Amount != pay.XOF(3500) || tr.Request.Recipient.Account != "acct_1" || tr.Request.Description != "Commande order-1" {
		t.Fatalf("transfer: %+v", tr)
	}

	// encaisse avec un provider sans payout (ex. Adyen sans platforms), paie via Wave
	collect := base{"paydunya"}
	wave := payoutProv{base{"wave"}, &calls, nil}
	plan, err = mp.Prepare(order(), sellers(), collect, mp.Options{PayoutProvider: wave})
	if err != nil || plan.Mode != mp.ModeAfterCharge || plan.Transfers[1].Request.Recipient.Account != "+221770000002" {
		t.Fatalf("cross-provider payout: %v %+v", err, plan)
	}

	// ForceAfterCharge ignore le natif disponible
	nat := both{base{"stripe"}, true, &calls}
	if plan, _ = mp.Prepare(order(), sellers(), nat, mp.Options{ForceAfterCharge: true}); plan.Mode != mp.ModeAfterCharge {
		t.Fatalf("ForceAfterCharge: %+v", plan)
	}
}

func TestPrepare_NeverSilentlyDropsASeller(t *testing.T) {
	var calls []pay.PayoutRequest
	// aucun mode possible
	if _, err := mp.Prepare(order(), sellers(), base{"wave"}, mp.Options{}); !errors.Is(err, mp.ErrNoSettlement) {
		t.Fatalf("no capability: %v", err)
	}
	// un vendeur sans compte chez le provider qui paie
	ss := sellers()
	ss["s2"] = mp.Seller{ID: "s2", Rule: rules("s2"), Accounts: map[string]string{"stripe": "acct_2"}}
	wave := payoutProv{base{"wave"}, &calls, nil}
	if _, err := mp.Prepare(order(), ss, wave, mp.Options{}); !errors.Is(err, mp.ErrNoSettlement) {
		t.Fatalf("missing account: %v", err)
	}
	// vendeur inconnu
	o := order()
	o.Lines = append(o.Lines, mp.Line{SellerID: "ghost", Amount: pay.XOF(500)})
	if _, err := mp.Prepare(o, sellers(), wave, mp.Options{}); err == nil {
		t.Fatal("unknown seller must fail")
	}
}

func TestExecute_ClaimGuardsAgainstDoublePayment(t *testing.T) {
	var calls []pay.PayoutRequest
	wave := payoutProv{base{"wave"}, &calls, nil}
	plan, err := mp.Prepare(order(), sellers(), wave, mp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	claimed := map[string]bool{} // = ta table payouts avec clé unique
	claim := func(_ context.Context, ref string) (bool, error) {
		if claimed[ref] {
			return false, nil
		}
		claimed[ref] = true
		return true, nil
	}
	provs := map[string]pay.Provider{"wave": wave}

	res := mp.Execute(context.Background(), plan, provs, claim)
	if len(calls) != 2 || res[0].Err != nil || res[0].Payout == nil || res[0].Skipped {
		t.Fatalf("first run: calls=%d %+v", len(calls), res)
	}
	// webhook rejoué : tout est déjà réservé, personne n'est payé deux fois
	res = mp.Execute(context.Background(), plan, provs, claim)
	if len(calls) != 2 || !res[0].Skipped || !res[1].Skipped {
		t.Fatalf("replay must not pay again: calls=%d %+v", len(calls), res)
	}

	// une erreur sur un vendeur n'arrête pas les autres
	calls = calls[:0]
	failing := payoutProv{base{"wave"}, &calls, pay.ErrAmbiguous}
	claimed = map[string]bool{}
	res = mp.Execute(context.Background(), plan, map[string]pay.Provider{"wave": failing}, claim)
	if len(res) != 2 || !errors.Is(res[0].Err, pay.ErrAmbiguous) || !errors.Is(res[1].Err, pay.ErrAmbiguous) || len(calls) != 2 {
		t.Fatalf("errors must be reported per transfer: %+v", res)
	}
}

// ---- ledger ----------------------------------------------------------------

func TestLedger_FullLifecycleBalances(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	shares, _ := mp.Split(order(), rules) // s1 net 3500 fee 500 ; s2 net 5300 fee 700

	var all []mp.Entry
	all = append(all, mp.SaleEntries("order-1", shares, now)...)
	b := mp.Balance(all, "XOF")
	if b["seller:s1"] != 3500 || b["seller:s2"] != 5300 || b[mp.PlatformAccount] != 1200 {
		t.Fatalf("after sale: %v", b)
	}

	// remboursement de 2000 sur la commande : réparti au prorata du brut (4000 / 6000)
	ref, err := mp.RefundEntries("order-1", "re_1", shares, pay.XOF(2000), mp.FeeRefundedProportionally, now)
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, ref...)
	b = mp.Balance(all, "XOF")
	// s1 : alloc 800, commission rendue 800*500/4000 = 100 → vendeur −700 ; s2 : alloc 1200, rendue 1200*700/6000 = 140 → vendeur −1060
	if b["seller:s1"] != 3500-700 || b["seller:s2"] != 5300-1060 || b[mp.PlatformAccount] != 1200-100-140 {
		t.Fatalf("after refund: %v", b)
	}
	// conservation : ce que le client récupère = ce que les comptes ont perdu
	if lost := (3500 + 5300 + 1200) - (b["seller:s1"] + b["seller:s2"] + b[mp.PlatformAccount]); lost != 2000 {
		t.Fatalf("refund must remove exactly 2000 from the ledger, removed %d", lost)
	}

	// litige de 1000 + 50 de frais, répercuté sur les vendeurs
	dis, err := mp.DisputeEntries("order-1", "dp_1", shares, pay.XOF(1000), pay.XOF(50), now)
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, dis...)
	before := mp.Balance(all, "XOF")
	// litige gagné : tout est restitué
	won, _ := mp.DisputeWonEntries("order-1", "dp_1", shares, pay.XOF(1000), pay.XOF(50), now)
	all = append(all, won...)
	after := mp.Balance(all, "XOF")
	if after["seller:s1"]-before["seller:s1"]+after["seller:s2"]-before["seller:s2"] != 1050 {
		t.Fatalf("won dispute must give back 1050: before=%v after=%v", before, after)
	}
	if after["seller:s1"] != 3500-700 || after["seller:s2"] != 5300-1060 {
		t.Fatalf("balances must return to post-refund state: %v", after)
	}

	// reversement du solde de s1, puis annulation par le provider
	all = append(all, mp.PayoutEntry("po:order-1:s1", "s1", pay.XOF(2800), now))
	if mp.Balance(all, "XOF")["seller:s1"] != 0 {
		t.Fatalf("payout should empty s1: %v", mp.Balance(all, "XOF"))
	}
	all = append(all, mp.PayoutReversedEntry("po:order-1:s1", "s1", pay.XOF(2800), now))
	if mp.Balance(all, "XOF")["seller:s1"] != 2800 {
		t.Fatalf("reversed payout must recredit: %v", mp.Balance(all, "XOF"))
	}
}

func TestLedger_KeysAreDeterministicAndUnique(t *testing.T) {
	now := time.Now()
	shares, _ := mp.Split(order(), rules)
	a := mp.SaleEntries("order-1", shares, now)
	b := mp.SaleEntries("order-1", shares, now.Add(time.Hour)) // rejoué plus tard
	seen := map[string]bool{}
	for i := range a {
		if a[i].Key != b[i].Key {
			t.Fatalf("keys must not depend on time: %q vs %q", a[i].Key, b[i].Key)
		}
		if seen[a[i].Key] {
			t.Fatalf("duplicate key %q", a[i].Key)
		}
		seen[a[i].Key] = true
	}
}

func TestLedger_RefundPoliciesAndBounds(t *testing.T) {
	now := time.Now()
	shares, _ := mp.Split(mp.Order{Reference: "o", Lines: []mp.Line{{SellerID: "s", Amount: pay.XOF(10000)}}}, func(string) mp.Rule { return mp.Rule{Rate: 1000} })
	for _, tc := range []struct {
		p                   mp.RefundPolicy
		wantSeller, wantFee int64
	}{
		{mp.FeeRefundedProportionally, -4500, -500}, // 5000 remboursés sur 10000 : la moitié de la commission (500 sur 1000) est rendue
		{mp.FeeKept, -5000, 0},
		{mp.FeeRefunded, -4000, -1000},
	} {
		es, err := mp.RefundEntries("o", "re", shares, pay.XOF(5000), tc.p, now)
		if err != nil {
			t.Fatal(err)
		}
		var s, f int64
		for _, e := range es {
			if e.Account == mp.PlatformAccount {
				f += e.Amount.Amount
			} else {
				s += e.Amount.Amount
			}
		}
		if s != tc.wantSeller || f != tc.wantFee || s+f != -5000 {
			t.Errorf("policy %d: seller=%d fee=%d (want %d/%d)", tc.p, s, f, tc.wantSeller, tc.wantFee)
		}
	}
	if _, err := mp.RefundEntries("o", "re", shares, pay.XOF(10001), mp.FeeKept, now); err == nil {
		t.Fatal("refunding more than the order must fail")
	}
	if _, err := mp.RefundEntries("o", "re", shares, pay.EUR(100), mp.FeeKept, now); err == nil {
		t.Fatal("currency mismatch must fail")
	}
}

func TestAvailable_HoldAndScheduledPayout(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	acct := mp.SellerAccount("s1")
	es := []mp.Entry{
		{Key: "a", Account: acct, Amount: pay.XOF(10000), At: now.Add(-10 * 24 * time.Hour)}, // vieux : disponible
		{Key: "b", Account: acct, Amount: pay.XOF(5000), At: now.Add(-2 * 24 * time.Hour)},   // récent : bloqué
		{Key: "c", Account: acct, Amount: pay.XOF(-1000), At: now.Add(-1 * time.Hour)},       // débit : immédiat
		{Key: "d", Account: mp.SellerAccount("s2"), Amount: pay.XOF(99999), At: now.Add(-30 * 24 * time.Hour)},
	}
	hold := 7 * 24 * time.Hour
	if got := mp.Available(es, acct, "XOF", now, hold); got != 9000 {
		t.Fatalf("available=%d want 9000", got)
	}
	// les débits dépassent le disponible : jamais négatif
	es = append(es, mp.Entry{Key: "e", Account: acct, Amount: pay.XOF(-50000), At: now})
	if got := mp.Available(es, acct, "XOF", now, hold); got != 0 {
		t.Fatalf("available must not be negative, got %d", got)
	}

	req, ok := mp.ScheduledPayout("s1", "+221770000001", "2026-W50", pay.XOF(9000), pay.XOF(5000))
	if !ok || req.Reference != "po:s1:2026-W50" || req.Amount != pay.XOF(9000) || req.Recipient.Account != "+221770000001" {
		t.Fatalf("%v %+v", ok, req)
	}
	if _, ok := mp.ScheduledPayout("s1", "x", "2026-W50", pay.XOF(4999), pay.XOF(5000)); ok {
		t.Fatal("below minimum must not pay out")
	}
}

// Avec des UUID v7 pour les commandes et les vendeurs, les références de reversement (et les clés du grand livre)
// restent uniques entre tenants et sous les limites des providers.
func TestPrepare_UUIDv7Identifiers(t *testing.T) {
	const s1, s2 = "0193f5c8-7b2a-7c3e-9d4f-1a2b3c4d5e6f", "0193f5c8-7b2b-7a10-8c21-3b4c5d6e7f80"
	const orderA, orderB = "0193f5c9-0001-7000-8000-00000000000a", "0193f5c9-0002-7000-8000-00000000000b"
	sellers := map[string]mp.Seller{
		s1: {ID: s1, Rule: mp.Rule{Rate: 1000}, Accounts: map[string]string{"wave": "+221770000001"}},
		s2: {ID: s2, Rule: mp.Rule{Rate: 1000}, Accounts: map[string]string{"wave": "+221770000002"}},
	}
	var calls []pay.PayoutRequest
	wave := payoutProv{base{"wave"}, &calls, nil}
	mk := func(ref string) mp.Order {
		return mp.Order{Reference: ref, Lines: []mp.Line{{SellerID: s1, Amount: pay.XOF(8000)}, {SellerID: s2, Amount: pay.XOF(2000)}}}
	}
	a, err := mp.Prepare(mk(orderA), sellers, wave, mp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := mp.Prepare(mk(orderB), sellers, wave, mp.Options{})

	seen := map[string]bool{}
	for _, tr := range append(append([]mp.Transfer{}, a.Transfers...), b.Transfers...) {
		ref := tr.Request.Reference
		if seen[ref] {
			t.Fatalf("duplicate payout reference %q", ref)
		}
		seen[ref] = true
		if len(ref) != len("po:")+36+1+36 || len("pay-payout-"+ref) > 255 { // limite d'idempotence Stripe : 255
			t.Fatalf("payout reference %q (%d chars)", ref, len(ref))
		}
	}
	if len(seen) != 4 {
		t.Fatalf("2 orders × 2 sellers = 4 distinct payouts, got %d", len(seen))
	}
	// les clés du grand livre suivent la même logique
	k := map[string]bool{}
	for _, o := range []*mp.Plan{a, b} {
		ref := orderA
		if o == b {
			ref = orderB
		}
		for _, e := range mp.SaleEntries(ref, o.Shares, time.Now()) {
			if k[e.Key] {
				t.Fatalf("duplicate ledger key %q", e.Key)
			}
			k[e.Key] = true
		}
	}
}
