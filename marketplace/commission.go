// Package marketplace calcule les commissions, répartit les paiements entre
// vendeurs et plateforme, choisit entre split natif et redistribution après
// encaissement, et produit les écritures d'un grand livre.
//
// Tout est pur : aucune base de données, aucun appel réseau. Ton app persiste
// les Entry avec ses propres requêtes (clé unique sur Entry.Key = idempotence).
package marketplace

import (
	"errors"
	"fmt"
	"sort"

	"github.com/noobmaisfier/pay"
)

// Rule est une règle de commission : Rate (points de base, 1000 = 10 %) +
// Fixed (unités minimales, une fois par vendeur et par commande), bornée par
// Min et Max (0 = pas de borne). La commission ne dépasse jamais le brut.
type Rule struct {
	Rate  int64
	Fixed int64
	Min   int64
	Max   int64
}

// Fee calcule la commission sur gross, en entiers, arrondie à l'unité la plus
// proche (0,5 vers le haut), sans débordement.
func (r Rule) Fee(gross int64) int64 {
	if gross <= 0 {
		return 0
	}
	// gross*Rate/10000 sans overflow : on découpe gross
	fee := (gross/10000)*r.Rate + ((gross%10000)*r.Rate+5000)/10000
	fee += r.Fixed
	if r.Min > 0 && fee < r.Min {
		fee = r.Min
	}
	if r.Max > 0 && fee > r.Max {
		fee = r.Max
	}
	if fee > gross {
		fee = gross
	}
	if fee < 0 {
		fee = 0
	}
	return fee
}

// Line est une ligne de commande vendue par un vendeur.
type Line struct {
	SellerID string
	Amount   pay.Money
}

// Order est une commande (éventuellement multi-vendeurs).
type Order struct {
	Reference string // = CheckoutRequest.Reference
	Lines     []Line
}

// Total est le montant à encaisser.
func (o Order) Total() (pay.Money, error) {
	if len(o.Lines) == 0 {
		return pay.Money{}, errors.New("marketplace: order has no lines")
	}
	total := pay.Money{Currency: o.Lines[0].Amount.Currency}
	for i, l := range o.Lines {
		if l.Amount.Currency != total.Currency {
			return pay.Money{}, fmt.Errorf("marketplace: line %d currency %s differs from %s", i, l.Amount.Currency, total.Currency)
		}
		if !l.Amount.IsPositive() {
			return pay.Money{}, fmt.Errorf("marketplace: line %d amount must be positive", i)
		}
		total.Amount += l.Amount.Amount
	}
	return total, nil
}

// Share est la part d'un vendeur sur une commande : Gross = Fee + Net.
type Share struct {
	SellerID string
	Gross    pay.Money
	Fee      pay.Money // commission de la plateforme
	Net      pay.Money // ce qui revient au vendeur
}

// Split calcule les parts par vendeur (ordre stable : par identifiant). La
// commission porte sur le brut TOTAL du vendeur dans la commande, pas ligne
// par ligne, donc Fixed n'est compté qu'une fois.
func Split(o Order, rule func(sellerID string) Rule) ([]Share, error) {
	if _, err := o.Total(); err != nil {
		return nil, err
	}
	gross := map[string]int64{}
	for _, l := range o.Lines {
		if l.SellerID == "" {
			return nil, errors.New("marketplace: line without SellerID")
		}
		gross[l.SellerID] += l.Amount.Amount
	}
	ids := make([]string, 0, len(gross))
	for id := range gross {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	cur := o.Lines[0].Amount.Currency
	shares := make([]Share, 0, len(ids))
	for _, id := range ids {
		fee := rule(id).Fee(gross[id])
		shares = append(shares, Share{
			SellerID: id,
			Gross:    pay.New(gross[id], cur),
			Fee:      pay.New(fee, cur),
			Net:      pay.New(gross[id]-fee, cur),
		})
	}
	return shares, nil
}

// Allocate répartit total proportionnellement à weights, en entiers, par la
// méthode du plus fort reste : la somme du résultat vaut exactement total.
func Allocate(total int64, weights []int64) ([]int64, error) {
	var sum int64
	for _, w := range weights {
		if w < 0 {
			return nil, errors.New("marketplace: negative weight")
		}
		sum += w
	}
	if sum == 0 {
		return nil, errors.New("marketplace: weights sum to zero")
	}
	out := make([]int64, len(weights))
	type rem struct {
		i int
		r int64
	}
	rems := make([]rem, len(weights))
	var given int64
	for i, w := range weights {
		// total*w/sum sans overflow : division euclidienne en deux temps
		q := (total/sum)*w + ((total%sum)*w)/sum
		r := ((total % sum) * w) % sum
		out[i], rems[i], given = q, rem{i, r}, given+q
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].r > rems[b].r })
	for left, k := total-given, 0; left > 0; left, k = left-1, k+1 {
		out[rems[k%len(rems)].i]++
	}
	return out, nil
}
