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

// reader : un provider dont on contrôle les relectures.
type reader struct {
	base
	get      func(id string) (*pay.Payout, error)
	find     func(ref string) ([]pay.Payout, error)
	getCalls int
}

func (r *reader) Payout(context.Context, pay.PayoutRequest) (*pay.Payout, error) { return nil, nil }
func (r *reader) GetPayout(_ context.Context, id string) (*pay.Payout, error) {
	r.getCalls++
	return r.get(id)
}
func (r *reader) FindPayoutByReference(_ context.Context, ref string) ([]pay.Payout, error) {
	return r.find(ref)
}

// noRead : comme PayDunya, aucune relecture possible.
type noRead struct{ base }

func (noRead) Payout(context.Context, pay.PayoutRequest) (*pay.Payout, error) { return nil, nil }
func (noRead) GetPayout(context.Context, string) (*pay.Payout, error) {
	return nil, pay.ErrUnsupported
}

var _ http.Handler // (import conservé pour base de marketplace_test.go)

func TestReconcile_ByIDAndByReference(t *testing.T) {
	wave := &reader{
		base: base{"wave"},
		get: func(id string) (*pay.Payout, error) {
			switch id {
			case "pt-ok":
				return &pay.Payout{ID: id, Status: pay.PayoutSucceeded}, nil
			case "pt-fail":
				return &pay.Payout{ID: id, Status: pay.PayoutFailed, FailureCode: "insufficient-funds"}, nil
			case "pt-run":
				return &pay.Payout{ID: id, Status: pay.PayoutPending}, nil
			}
			return nil, pay.ErrNotFound
		},
		find: func(ref string) ([]pay.Payout, error) {
			switch ref {
			case "po:found":
				return []pay.Payout{{ID: "pt-9", Status: pay.PayoutSucceeded}}, nil
			case "po:dup":
				return []pay.Payout{{ID: "pt-1", Status: pay.PayoutSucceeded}, {ID: "pt-2", Status: pay.PayoutSucceeded}}, nil
			case "po:mixed": // un échec puis un succès : le succès l'emporte, pas de doublon vivant
				return []pay.Payout{{ID: "pt-1", Status: pay.PayoutFailed}, {ID: "pt-2", Status: pay.PayoutSucceeded}}, nil
			case "po:down":
				return nil, &pay.Error{Provider: "wave", Retryable: true}
			}
			return nil, nil
		},
	}
	provs := map[string]pay.Provider{"wave": wave, "paydunya": noRead{base{"paydunya"}}}
	recs := []mp.PayoutRecord{
		{Reference: "po:1", Provider: "wave", ProviderPayoutID: "pt-ok"},
		{Reference: "po:2", Provider: "wave", ProviderPayoutID: "pt-fail"},
		{Reference: "po:3", Provider: "wave", ProviderPayoutID: "pt-run"},
		{Reference: "po:4", Provider: "wave", ProviderPayoutID: "pt-gone"},
		{Reference: "po:found", Provider: "wave"}, // ambigu : pas d'id, on cherche par Reference
		{Reference: "po:nothing", Provider: "wave"},
		{Reference: "po:dup", Provider: "wave"},
		{Reference: "po:mixed", Provider: "wave"},
		{Reference: "po:down", Provider: "wave"},
		{Reference: "po:pd", Provider: "paydunya", ProviderPayoutID: "tx-1"},
		{Reference: "po:x", Provider: "nobody"},
	}
	got := mp.ReconcilePayouts(context.Background(), provs, recs)
	want := []mp.Verdict{
		mp.VerdictSucceeded, mp.VerdictFailed, mp.VerdictPending, mp.VerdictNotFound,
		mp.VerdictSucceeded, mp.VerdictNotFound, mp.VerdictSucceeded, mp.VerdictSucceeded,
		mp.VerdictUnknown, mp.VerdictUnknown, mp.VerdictUnknown,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d results", len(got))
	}
	for i := range want {
		if got[i].Verdict != want[i] {
			t.Errorf("%s: verdict %s, want %s (err=%v)", recs[i].Reference, got[i].Verdict, want[i], got[i].Err)
		}
	}
	if got[1].Payout.FailureCode != "insufficient-funds" || got[4].Payout.ID != "pt-9" {
		t.Fatalf("payout details lost: %+v %+v", got[1].Payout, got[4].Payout)
	}
	if !got[6].Duplicate || got[7].Duplicate || got[4].Duplicate {
		t.Fatalf("duplicate detection: dup=%v mixed=%v single=%v", got[6].Duplicate, got[7].Duplicate, got[4].Duplicate)
	}
	// un provider sans lecture ni recherche : erreur explicite, pas de faux verdict
	if got[9].Err == nil || got[10].Err == nil || got[8].Err == nil {
		t.Fatalf("errors must be reported: %v %v %v", got[8].Err, got[9].Err, got[10].Err)
	}
}

func TestWaitForPayout(t *testing.T) {
	statuses := []pay.PayoutStatus{pay.PayoutPending, pay.PayoutPending, pay.PayoutSucceeded}
	i := 0
	p := &reader{base: base{"wave"}, get: func(id string) (*pay.Payout, error) {
		s := statuses[min(i, len(statuses)-1)]
		i++
		return &pay.Payout{ID: id, Status: s}, nil
	}}
	var now time.Time = time.Unix(0, 0)
	var sleeps []time.Duration
	o := mp.WaitOptions{
		Interval: time.Second, Max: 2 * time.Second, Timeout: time.Minute,
		Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return nil
		},
	}
	po, err := mp.WaitForPayout(context.Background(), p, "pt-1", o)
	if err != nil || po.Status != pay.PayoutSucceeded || p.getCalls != 3 {
		t.Fatalf("%v %+v calls=%d", err, po, p.getCalls)
	}
	if len(sleeps) != 2 || sleeps[0] != time.Second || sleeps[1] != 1500*time.Millisecond {
		t.Fatalf("backoff: %v", sleeps)
	}

	// jamais terminé : on rend le dernier état et ErrStillPending, sans dormir au-delà du délai
	now, sleeps, i = time.Unix(0, 0), nil, 0
	statuses = []pay.PayoutStatus{pay.PayoutPending}
	o.Timeout = 4 * time.Second
	po, err = mp.WaitForPayout(context.Background(), p, "pt-1", o)
	var total time.Duration
	for _, d := range sleeps {
		total += d
	}
	if !errors.Is(err, mp.ErrStillPending) || po == nil || po.Status != pay.PayoutPending || total > o.Timeout {
		t.Fatalf("%v %+v slept=%v", err, po, total)
	}

	// panne passagère tolérée ; erreur définitive remontée
	n := 0
	flaky := &reader{base: base{"wave"}, get: func(id string) (*pay.Payout, error) {
		n++
		if n == 1 {
			return nil, &pay.Error{Provider: "wave", Retryable: true}
		}
		return &pay.Payout{ID: id, Status: pay.PayoutFailed}, nil
	}}
	now, sleeps = time.Unix(0, 0), nil
	if po, err = mp.WaitForPayout(context.Background(), flaky, "x", o); err != nil || po.Status != pay.PayoutFailed {
		t.Fatalf("transient error must be tolerated: %v %+v", err, po)
	}
	gone := &reader{base: base{"wave"}, get: func(string) (*pay.Payout, error) { return nil, pay.ErrNotFound }}
	if _, err = mp.WaitForPayout(context.Background(), gone, "x", o); !errors.Is(err, pay.ErrNotFound) {
		t.Fatalf("definitive error: %v", err)
	}
}
