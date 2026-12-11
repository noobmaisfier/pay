package pay_test

import (
	"context"
	"errors"
	"testing"

	"github.com/noobmaisfier/pay"
)

func TestValidateSplits(t *testing.T) {
	total := pay.XOF(10000)
	ok := []pay.Split{
		{Role: pay.SplitSeller, Account: "acct_1", Amount: pay.XOF(9000)},
		{Role: pay.SplitPlatform, Amount: pay.XOF(1000)},
	}
	if err := pay.ValidateSplits(total, ok); err != nil {
		t.Fatal(err)
	}
	if err := pay.ValidateSplits(total, nil); err != nil {
		t.Fatalf("no splits is valid: %v", err)
	}
	bad := map[string][]pay.Split{
		"sum differs":       {{Role: pay.SplitSeller, Account: "a", Amount: pay.XOF(9000)}},
		"seller no account": {{Role: pay.SplitSeller, Amount: pay.XOF(9000)}, {Role: pay.SplitPlatform, Amount: pay.XOF(1000)}},
		"zero amount":       {{Role: pay.SplitSeller, Account: "a", Amount: pay.XOF(10000)}, {Role: pay.SplitPlatform, Amount: pay.XOF(0)}},
		"currency":          {{Role: pay.SplitSeller, Account: "a", Amount: pay.EUR(10000)}},
		"two platforms":     {{Role: pay.SplitPlatform, Amount: pay.XOF(5000)}, {Role: pay.SplitPlatform, Amount: pay.XOF(5000)}},
		"unknown role":      {{Role: "x", Amount: pay.XOF(10000)}},
	}
	for name, s := range bad {
		if err := pay.ValidateSplits(total, s); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

type splitFake struct {
	fake
	can bool
}

func (s *splitFake) CanSplit([]pay.Split) bool { return s.can }

func TestRouter_SplitsNeverSilentlyDropped(t *testing.T) {
	wave := &fake{name: "wave"} // pas NativeSplitter
	stripeNo := &splitFake{fake: fake{name: "stripe"}, can: false}
	adyen := &splitFake{fake: fake{name: "adyen"}, can: true}
	req := pay.CheckoutRequest{
		Reference: "o1", Amount: pay.XOF(10000), SuccessURL: "https://x/ok", CancelURL: "https://x/ko",
		Splits: []pay.Split{
			{Role: pay.SplitSeller, Account: "bal_1", Amount: pay.XOF(9000)},
			{Role: pay.SplitPlatform, Amount: pay.XOF(1000)},
		},
	}

	// aucun provider éligible → ErrUnsupported, et personne n'est appelé
	r := pay.NewRouter(wave, stripeNo).Default("wave", "stripe")
	if _, err := r.CreateCheckout(context.Background(), req); !errors.Is(err, pay.ErrUnsupported) || wave.calls+stripeNo.calls != 0 {
		t.Fatalf("want ErrUnsupported without calling anyone: %v calls=%d", err, wave.calls+stripeNo.calls)
	}
	// les providers non éligibles sont sautés, le premier éligible est utilisé
	r = pay.NewRouter(wave, stripeNo, adyen).Default("wave", "stripe", "adyen")
	co, err := r.CreateCheckout(context.Background(), req)
	if err != nil || co.Provider != "adyen" || wave.calls != 0 {
		t.Fatalf("must skip ineligible providers: %v %+v", err, co)
	}
	// somme incohérente : rejetée avant tout routage
	req.Splits[0].Amount = pay.XOF(1)
	if _, err := r.CreateCheckout(context.Background(), req); err == nil || adyen.calls != 1 {
		t.Fatalf("inconsistent splits must be rejected: %v", err)
	}
}

func TestPayoutRequestValidate(t *testing.T) {
	ok := pay.PayoutRequest{Reference: "po-1", Amount: pay.XOF(5000), Recipient: pay.Recipient{Account: "+221771234567"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*pay.PayoutRequest){
		"no reference": func(r *pay.PayoutRequest) { r.Reference = "" },
		"zero amount":  func(r *pay.PayoutRequest) { r.Amount = pay.XOF(0) },
		"no currency":  func(r *pay.PayoutRequest) { r.Amount.Currency = "" },
		"no recipient": func(r *pay.PayoutRequest) { r.Recipient.Account = "" },
	} {
		r := ok
		mod(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}
