package adyen_test

import (
	"context"
	"os"

	"github.com/noobmaisfier/pay"
	"github.com/noobmaisfier/pay/providers/adyen"
)

// BEGIN adyen_setup
// Deux clients dans le même routeur : capture automatique et capture manuelle.
// Chacun a son endpoint webhook (/webhooks/adyen, /webhooks/adyen-manual) et sa clé HMAC.
func ExampleNew() {
	auto, err := adyen.New(adyen.Config{
		APIKey:          os.Getenv("ADYEN_API_KEY"),
		MerchantAccount: "MaBoutiqueECOM",
		HMACKey:         os.Getenv("ADYEN_HMAC_KEY"), // hexadécimal, Customer Area → Webhooks → Security
		// Live: true, LiveURLPrefix: "1797a841fbb37ca7-AdyenDemo", // production : préfixe de Customer Area → API URLs
	})
	if err != nil {
		panic(err)
	}
	manual, err := adyen.New(adyen.Config{
		APIKey:          os.Getenv("ADYEN_API_KEY"),
		MerchantAccount: "MaBoutiqueECOM",
		HMACKey:         os.Getenv("ADYEN_HMAC_KEY_MANUAL"),
		ManualCapture:   true,
		Name:            "adyen-manual",
	})
	if err != nil {
		panic(err)
	}
	_ = pay.NewRouter(auto, manual)
}

// END adyen_setup

// BEGIN adyen_manual_capture
// Capture manuelle : payment.authorized (fonds réservés) → tu vérifies stock/fraude → Capture ou Void.
// Le résultat arrive par webhook : CAPTURE → payment.succeeded, CANCELLATION → payment.canceled.
func ExampleClient_Capture() {
	client, _ := adyen.New(adyen.Config{APIKey: "k", MerchantAccount: "m", HMACKey: "00", ManualCapture: true})
	ctx := context.Background()

	// e est l'événement payment.authorized reçu plus tôt ; tu as stocké e.Payment.TransactionID (PSP reference)
	pspReference := "8535"

	// OK : encaisse. Le montant est OBLIGATOIRE ; une capture partielle annule le reste de l'autorisation.
	_ = client.Capture(ctx, pay.CaptureRequest{
		PaymentID: pspReference,
		Amount:    pay.EUR(5000),
		Reference: "capture:order-44", // idempotence : rejouer ne capture pas deux fois
	})

	// ou refus : libère les fonds du client
	_ = client.Void(ctx, pspReference, "void:order-44")
}

// END adyen_manual_capture

// BEGIN adyen_splits
// Splits natifs Adyen for Platforms : plusieurs vendeurs (balance accounts) + commission.
func ExampleClient_CanSplit() {
	client, _ := adyen.New(adyen.Config{APIKey: "k", MerchantAccount: "m", HMACKey: "00"})
	req := pay.CheckoutRequest{
		Reference:  "order-45",
		Amount:     pay.EUR(10000),
		SuccessURL: "https://shop.example/ok",
		CancelURL:  "https://shop.example/ko", // ignoré : Adyen n'a qu'un returnUrl
		Splits: []pay.Split{
			{Role: pay.SplitSeller, Account: "BA_seller1", Amount: pay.EUR(5000), Reference: "line-1"},
			{Role: pay.SplitSeller, Account: "BA_seller2", Amount: pay.EUR(4000), Reference: "line-2"},
			{Role: pay.SplitPlatform, Amount: pay.EUR(1000), Reference: "fee-1"}, // type "Commission"
		},
	}
	if client.CanSplit(req.Splits) {
		_, _ = client.CreateCheckout(context.Background(), req)
	}
}

// END adyen_splits
