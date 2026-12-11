package marketplace

import (
	"context"
	"errors"
	"fmt"

	"github.com/noobmaisfier/pay"
)

// Mode dit comment les vendeurs sont payés.
type Mode string

const (
	// ModeNative : le provider répartit PENDANT l'encaissement (Stripe Connect,
	// Adyen for Platforms) : passe Plan.Splits dans CheckoutRequest.Splits.
	ModeNative Mode = "native"
	// ModeAfterCharge : la plateforme encaisse tout, puis reverse chaque vendeur
	// avec Payouter (Wave Payout, PayDunya PER, transferts Stripe) : exécute
	// Plan.Transfers quand payment.succeeded arrive.
	ModeAfterCharge Mode = "after_charge"
)

// Seller décrit un vendeur : sa règle de commission et ses comptes chez chaque
// provider (clé = pay.Provider.Name()).
type Seller struct {
	ID   string
	Rule Rule
	// Accounts : identifiant du bénéficiaire par provider. Stripe : acct_... ;
	// Adyen : balance account id ; Wave : numéro E.164 ; PayDunya : alias du compte.
	Accounts map[string]string
	Name     string // pour la vérification du nom chez Wave
}

// Transfer est un reversement à exécuter après encaissement.
type Transfer struct {
	SellerID string
	Provider string // nom du provider qui paie
	Request  pay.PayoutRequest
}

// Plan est le résultat de Prepare.
type Plan struct {
	Mode      Mode
	Total     pay.Money
	Shares    []Share
	Splits    []pay.Split // ModeNative
	Transfers []Transfer  // ModeAfterCharge
}

// Options règle Prepare.
type Options struct {
	// PayoutProvider paie les vendeurs en mode après-encaissement (défaut : le
	// provider qui encaisse). Permet d'encaisser via PayDunya et de payer via Wave.
	PayoutProvider pay.Provider
	// ForceAfterCharge ignore le split natif même s'il est disponible.
	ForceAfterCharge bool
	// Description des reversements (≤ 40 caractères pour Wave).
	Description string
}

// ErrNoSettlement : ni split natif ni reversement possible avec ces providers.
var ErrNoSettlement = errors.New("marketplace: no way to pay sellers with these providers")

// Prepare choisit le mode de règlement pour une commande :
//  1. split natif si le provider qui encaisse le supporte pour CES parts et que
//     chaque vendeur a un compte chez lui ;
//  2. sinon reversement après encaissement via un Payouter, si chaque vendeur a
//     un compte chez le provider qui paie ;
//  3. sinon ErrNoSettlement (jamais d'abandon silencieux d'une part).
//
// Les références de reversement sont déterministes ("po:<commande>:<vendeur>") :
// rejouer Prepare redonne les mêmes, ce qui rend l'exécution idempotente.
func Prepare(o Order, sellers map[string]Seller, collect pay.Provider, opt Options) (*Plan, error) {
	total, err := o.Total()
	if err != nil {
		return nil, err
	}
	shares, err := Split(o, func(id string) Rule { return sellers[id].Rule })
	if err != nil {
		return nil, err
	}
	for _, sh := range shares {
		if _, ok := sellers[sh.SellerID]; !ok {
			return nil, fmt.Errorf("marketplace: unknown seller %q", sh.SellerID)
		}
	}
	plan := &Plan{Total: total, Shares: shares}

	// 1. split natif
	if ns, ok := collect.(pay.NativeSplitter); ok && !opt.ForceAfterCharge {
		if splits, ok := nativeSplits(shares, sellers, collect.Name(), total); ok && ns.CanSplit(splits) {
			plan.Mode, plan.Splits = ModeNative, splits
			return plan, pay.ValidateSplits(total, splits)
		}
	}

	// 2. reversement après encaissement
	payer := opt.PayoutProvider
	if payer == nil {
		payer = collect
	}
	if _, ok := payer.(pay.Payouter); !ok {
		return nil, fmt.Errorf("%w: %q cannot split natively for this order and has no payouts", ErrNoSettlement, payer.Name())
	}
	for _, sh := range shares {
		if sh.Net.Amount == 0 {
			continue // la commission absorbe tout : rien à reverser
		}
		acct := sellers[sh.SellerID].Accounts[payer.Name()]
		if acct == "" {
			return nil, fmt.Errorf("%w: seller %q has no %s account", ErrNoSettlement, sh.SellerID, payer.Name())
		}
		plan.Transfers = append(plan.Transfers, Transfer{
			SellerID: sh.SellerID,
			Provider: payer.Name(),
			Request: pay.PayoutRequest{
				Reference:   "po:" + o.Reference + ":" + sh.SellerID,
				Amount:      sh.Net,
				Recipient:   pay.Recipient{Account: acct, Name: sellers[sh.SellerID].Name},
				Description: opt.Description,
			},
		})
	}
	plan.Mode = ModeAfterCharge
	return plan, nil
}

func nativeSplits(shares []Share, sellers map[string]Seller, provider string, total pay.Money) ([]pay.Split, bool) {
	var out []pay.Split
	var fees int64
	for _, sh := range shares {
		fees += sh.Fee.Amount
		if sh.Net.Amount == 0 {
			continue
		}
		acct := sellers[sh.SellerID].Accounts[provider]
		if acct == "" {
			return nil, false
		}
		out = append(out, pay.Split{Role: pay.SplitSeller, Account: acct, Amount: sh.Net, Reference: sh.SellerID})
	}
	if fees > 0 {
		out = append(out, pay.Split{Role: pay.SplitPlatform, Amount: pay.New(fees, total.Currency)})
	}
	return out, len(out) > 0
}

// Execute exécute les reversements d'un plan avec les providers fournis
// (clé = nom). Pour chaque transfert, appelle claim AVANT de payer :
//
//	claim(ctx, reference) → (true, nil)  : tu as réservé cette Reference (INSERT ... ON CONFLICT DO NOTHING
//	                                       réussi) : on paie ;
//	                        (false, nil) : déjà réservée par un autre passage : on saute.
//
// C'est ton idempotence, adossée à ta base : sans elle, un retry de webhook
// paierait deux fois sur un provider sans clé d'idempotence (PayDunya).
// Les résultats sont renvoyés dans l'ordre ; une erreur n'arrête pas les autres
// vendeurs. En cas d'erreur pay.ErrAmbiguous, ne rejoue pas avant vérification.
func Execute(ctx context.Context, plan *Plan, providers map[string]pay.Provider, claim func(ctx context.Context, reference string) (bool, error)) []Result {
	res := make([]Result, 0, len(plan.Transfers))
	for _, tr := range plan.Transfers {
		r := Result{Transfer: tr}
		ok, err := claim(ctx, tr.Request.Reference)
		switch {
		case err != nil:
			r.Err = err
		case !ok:
			r.Skipped = true
		default:
			po, ok := providers[tr.Provider].(pay.Payouter)
			if !ok {
				r.Err = fmt.Errorf("marketplace: provider %q is not a Payouter", tr.Provider)
				break
			}
			r.Payout, r.Err = po.Payout(ctx, tr.Request)
		}
		res = append(res, r)
	}
	return res
}

// Result est l'issue d'un reversement exécuté par Execute.
type Result struct {
	Transfer Transfer
	Payout   *pay.Payout
	Skipped  bool // déjà réservé ailleurs
	Err      error
}
