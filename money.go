package pay

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Money est un montant en unités minimales de la devise (centimes pour EUR,
// francs pour XOF qui n'a pas de décimales). Ne jamais utiliser de float.
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"` // ISO 4217, majuscules : "XOF", "EUR"
}

// New construit un Money en normalisant la devise en majuscules.
func New(amount int64, currency string) Money {
	return Money{Amount: amount, Currency: strings.ToUpper(strings.TrimSpace(currency))}
}

// XOF est un raccourci pour le franc CFA (UEMOA, dont le Sénégal).
func XOF(amount int64) Money { return New(amount, "XOF") }

// EUR est un raccourci pour l'euro (en centimes).
func EUR(cents int64) Money { return New(cents, "EUR") }

var zeroDecimal = map[string]bool{
	"XOF": true, "XAF": true, "XPF": true, "KMF": true, "DJF": true, "GNF": true,
	"BIF": true, "RWF": true, "UGX": true, "JPY": true, "KRW": true, "VND": true,
	"CLP": true, "PYG": true, "VUV": true,
}

var threeDecimal = map[string]bool{
	"BHD": true, "IQD": true, "JOD": true, "KWD": true, "LYD": true, "OMR": true, "TND": true,
}

// Exponent renvoie le nombre de décimales de la devise (0, 2 ou 3).
func (m Money) Exponent() int {
	switch {
	case zeroDecimal[m.Currency]:
		return 0
	case threeDecimal[m.Currency]:
		return 3
	default:
		return 2
	}
}

// IsPositive indique si le montant est strictement positif.
func (m Money) IsPositive() bool { return m.Amount > 0 }

// IsZero indique si Money est la valeur zéro (aucun montant, aucune devise).
func (m Money) IsZero() bool { return m.Amount == 0 && m.Currency == "" }

// Decimal formate le montant en chaîne décimale ("1000" pour 1000 XOF,
// "10.50" pour 1050 centimes d'EUR). C'est le format attendu par Wave.
func (m Money) Decimal() string {
	exp := m.Exponent()
	if exp == 0 {
		return strconv.FormatInt(m.Amount, 10)
	}
	neg := m.Amount < 0
	v := m.Amount
	if neg {
		v = -v
	}
	div := int64(1)
	for i := 0; i < exp; i++ {
		div *= 10
	}
	s := fmt.Sprintf("%d.%0*d", v/div, exp, v%div)
	if neg {
		s = "-" + s
	}
	return s
}

func (m Money) String() string { return m.Decimal() + " " + m.Currency }

// ParseDecimal convertit une chaîne décimale ("10.5") en Money dans la devise donnée.
func ParseDecimal(s, currency string) (Money, error) {
	m := New(0, currency)
	s = strings.TrimSpace(s)
	if s == "" {
		return m, errors.New("pay: empty amount")
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	exp := m.Exponent()
	if len(frac) > exp {
		// tolère les zéros de fin ("1000.00" pour XOF)
		if strings.Trim(frac[exp:], "0") != "" {
			return m, fmt.Errorf("pay: amount %q has too many decimals for %s", s, m.Currency)
		}
		frac = frac[:exp]
	}
	for len(frac) < exp {
		frac += "0"
	}
	n, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return m, fmt.Errorf("pay: invalid amount %q: %w", s, err)
	}
	if neg {
		n = -n
	}
	m.Amount = n
	return m, nil
}
