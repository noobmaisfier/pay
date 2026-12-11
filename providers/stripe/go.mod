module github.com/noobmaisfier/pay/providers/stripe

go 1.27.5

require (
	github.com/noobmaisfier/pay v0.0.0
	github.com/stripe/stripe-go/v87 v87.2.0
)

require github.com/shopspring/decimal v1.6.0 // indirect

// Dev local : retire cette ligne une fois github.com/noobmaisfier/pay taggé (v0.1.0...).
replace github.com/noobmaisfier/pay => ../..
