package stripe_test

import (
	"context"
	"os"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/providers/stripe"
)

// BEGIN stripe_setup
func ExampleNew() {
	client, err := stripe.New(stripe.Config{
		SecretKey:     os.Getenv("STRIPE_SECRET_KEY"),     // sk_live_... / sk_test_...
		WebhookSecret: os.Getenv("STRIPE_WEBHOOK_SECRET"), // whsec_... du endpoint /webhooks/stripe
	})
	if err != nil {
		panic(err)
	}
	_ = pay.NewRouter(client).Route(pay.Currency("EUR", "USD"), "stripe")
}

// END stripe_setup

// BEGIN stripe_split
// Split natif Stripe : UN vendeur (compte connecté acct_...) + ta commission (application fee).
// Plusieurs vendeurs : CanSplit renvoie false, utilise Payout (transferts) après encaissement.
func ExampleClient_CanSplit() {
	client, _ := stripe.New(stripe.Config{SecretKey: "sk_test_x", WebhookSecret: "whsec_x"})
	req := pay.CheckoutRequest{
		Reference:  "order-42",
		Amount:     pay.EUR(10000),
		SuccessURL: "https://shop.example/ok",
		CancelURL:  "https://shop.example/ko",
		Splits: []pay.Split{
			{Role: pay.SplitSeller, Account: "acct_1Seller", Amount: pay.EUR(9000)},
			{Role: pay.SplitPlatform, Amount: pay.EUR(1000)}, // → application_fee_amount
		},
	}
	if client.CanSplit(req.Splits) {
		_, _ = client.CreateCheckout(context.Background(), req)
	}
}

// END stripe_split

// BEGIN stripe_payout
// Transfert vers un compte connecté ("separate charges and transfers"), idempotent via Reference.
func ExampleClient_Payout() {
	client, _ := stripe.New(stripe.Config{SecretKey: "sk_test_x", WebhookSecret: "whsec_x"})
	_, _ = client.Payout(context.Background(), pay.PayoutRequest{
		Reference:   "po:order-42:seller1",
		Amount:      pay.EUR(5000),
		Recipient:   pay.Recipient{Account: "acct_1Seller"},
		Description: "Commande order-42",
		Metadata:    map[string]string{"transfer_group": "order-42"},
	})
}

// END stripe_payout
