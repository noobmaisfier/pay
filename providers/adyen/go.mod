module github.com/noobmaisfier/pay/providers/adyen

go 1.27.5

require (
	github.com/adyen/adyen-go-api-library/v21 v21.2.3
	github.com/noobmaisfier/pay v0.0.0
)

require golang.org/x/oauth2 v0.38.0 // indirect

// Dev local : retire cette ligne une fois github.com/noobmaisfier/pay taggé (v0.1.0...).
replace github.com/noobmaisfier/pay => ../..
