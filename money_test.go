package pay_test

import (
	"testing"

	"github.com/noobmaisfier/pay"
)

func TestMoneyDecimalAndParse(t *testing.T) {
	cases := []struct {
		m    pay.Money
		want string
	}{
		{pay.XOF(1000), "1000"},
		{pay.EUR(1050), "10.50"},
		{pay.EUR(5), "0.05"},
		{pay.New(1234, "tnd"), "1.234"},
		{pay.EUR(-250), "-2.50"},
	}
	for _, tc := range cases {
		if got := tc.m.Decimal(); got != tc.want {
			t.Errorf("%v.Decimal()=%q want %q", tc.m, got, tc.want)
		}
		back, err := pay.ParseDecimal(tc.want, tc.m.Currency)
		if err != nil || back != tc.m {
			t.Errorf("round trip %q: %v %v", tc.want, back, err)
		}
	}
	if m, err := pay.ParseDecimal("1000.00", "XOF"); err != nil || m != pay.XOF(1000) {
		t.Errorf("trailing zeros on XOF must be tolerated: %v %v", m, err)
	}
	if _, err := pay.ParseDecimal("10.5", "XOF"); err == nil {
		t.Error("fractional XOF must be rejected")
	}
	if _, err := pay.ParseDecimal("abc", "EUR"); err == nil {
		t.Error("garbage must be rejected")
	}
}

func TestStatusTransitions(t *testing.T) {
	ok := [][2]pay.Status{
		{pay.StatusPending, pay.StatusSucceeded}, {pay.StatusPending, pay.StatusExpired},
		{pay.StatusPending, pay.StatusFailed}, {pay.StatusSucceeded, pay.StatusRefunded},
		{pay.StatusExpired, pay.StatusSucceeded}, {pay.StatusFailed, pay.StatusSucceeded}, // l'argent reçu l'emporte
		{pay.StatusPending, pay.StatusAuthorized}, {pay.StatusAuthorized, pay.StatusSucceeded},
		{pay.StatusAuthorized, pay.StatusCanceled}, {pay.StatusAuthorized, pay.StatusExpired},
		{pay.StatusPending, pay.StatusCanceled}, {pay.StatusCanceled, pay.StatusSucceeded}, // capture arrivée malgré l'annulation : à voir
	}
	for _, p := range ok {
		if !p[0].CanTransitionTo(p[1]) {
			t.Errorf("%s → %s should be allowed", p[0], p[1])
		}
	}
	bad := [][2]pay.Status{
		{pay.StatusSucceeded, pay.StatusPending}, {pay.StatusExpired, pay.StatusFailed},
		{pay.StatusSucceeded, pay.StatusSucceeded}, {pay.StatusRefunded, pay.StatusSucceeded},
		{pay.StatusSucceeded, pay.StatusAuthorized}, {pay.StatusAuthorized, pay.StatusPending}, {pay.StatusAuthorized, pay.StatusFailed},
		{pay.StatusCanceled, pay.StatusAuthorized},
	}
	for _, p := range bad {
		if p[0].CanTransitionTo(p[1]) {
			t.Errorf("%s → %s should be rejected", p[0], p[1])
		}
	}
}

func TestStatusFinal(t *testing.T) {
	for s, want := range map[pay.Status]bool{
		pay.StatusPending: false, pay.StatusAuthorized: false,
		pay.StatusSucceeded: true, pay.StatusFailed: true, pay.StatusExpired: true,
		pay.StatusCanceled: true, pay.StatusRefunded: true,
	} {
		if s.Final() != want {
			t.Errorf("%s.Final() = %v, want %v", s, s.Final(), want)
		}
	}
}
