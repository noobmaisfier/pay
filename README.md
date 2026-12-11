# pay

Lib de paiement Go **flexible** pour SaaS et marketplaces : un cœur sans dépendance, des adapters par provider, des briques pures (commissions, grand livre, abonnements) et un client TypeScript. **Aucune base de données imposée** : ton app persiste avec qlx.

```
pay/                       cœur (stdlib) : Money, Payment, Event, Router, WebhookHandler, Split, Payouter
providers/wave/            Wave          (HTTP direct, stdlib)
providers/paydunya/        PayDunya      (HTTP direct, stdlib)
providers/stripe/          Stripe        (SDK officiel stripe-go v87, module séparé)
providers/adyen/           Adyen         (SDK officiel adyen-go-api-library v21, module séparé)
marketplace/               commissions, choix split natif / reversement, grand livre (pur)
billing/                   abonnements : calendrier, factures, relances, grâce (pur)
payhttp/                   handlers net/http pour le client TypeScript
client-ts/                 @noobmaisfier/pay-client (fetch, polling, hooks React)
contract/                  fixtures JSON partagées par les tests Go et TypeScript
migrations/                SQL à copier dans tes migrations qlx
examples/                  shop (paiement simple), marketplace (reversements + grand livre)
```

## Documentation pour assistants IA

`llms-full.txt` est la documentation complète en un seul fichier (règles à suivre, concepts, providers, marketplace, abonnements, client TypeScript, workflows, SQL, dépannage, API Go et TypeScript) ; `llms.txt` en est l'index. Ils sont **générés depuis le code** par `python3 tools/gen_llms_full.py` : signatures `go doc`, fichiers `.d.ts`, extraits de code **compilés** (`examples/workflows`, `example_test.go`, `client-ts/examples`), SQL et fixtures JSON. Le script refuse de produire une doc qui cite un identifiant inexistant. Pour modifier la narration, édite `tools/llms_template.md` puis relance le script (Go et Node requis ; lance d'abord `go mod tidy` dans `providers/stripe` et `providers/adyen`, et `npm run build` dans `client-ts`).

## Ce que chaque provider sait faire

| | Checkout | Remboursement | Expirer | Split **dans** le paiement | Reversement **après** | Événements |
|---|---|---|---|---|---|---|
| **Wave** | ✓ | total seulement | ✓ | – | ✓ Payout (idempotent, relecture par référence) | paiement, tentative échouée (**aucun** événement de reversement) |
| **PayDunya** | ✓ | – | – | – | ✓ PER (**sans** idempotence ni relecture) | paiement, tentative échouée, annulé |
| **Stripe** | ✓ | ✓ | ✓ | ✓ **un** vendeur (Connect) | ✓ transferts Connect (idempotent) | + remboursements, litiges |
| **Adyen** | ✓ Pay by Link, capture auto **ou manuelle** | ✓ | ✓ | ✓ plusieurs vendeurs (Platforms) | – | + remboursements, litiges, autorisation/capture |

Un provider qui ne supporte pas une capacité **refuse** (`ErrUnsupported`) au lieu de l'ignorer : jamais de part de vendeur perdue en silence.

## Principes

- **Petites interfaces par capacité**, détectées par assertion de type : `Provider`, `Refunder`, `Expirer`, `ReferenceFinder`, `NativeSplitter`, `Payouter`, `PayoutFinder`, `Capturer`, `Voider`, `BatchParser`, `WebhookResponder`.
- **Pas de repository pattern** : la lib ne persiste rien. Elle rend des valeurs (`Event`, `Entry`, `Subscription`) ; tu écris les requêtes qlx dans ton service. Les clés d'idempotence sont **déterministes** (`Event.ID`, `Entry.Key`, `Payout.Reference`, `billing.Reference`) : mets-les sous contrainte `UNIQUE`.
- **Identifiants UUID v7** (`migrations/000_uuidv7.sql` : natif en PostgreSQL 18, repli sinon ; `uuid.NewV7` côté Go) : triés par création, et **uniques entre tenants**, ce dont dépendent les clés d'idempotence (`sale:<commande>:<vendeur>`, `po:...`, `sub_<id>_...`).
- **Montants en entiers** (`Money{Amount, Currency}`), XOF sans décimales. Aucun flottant.
- **Statuts** : `pending → authorized → succeeded`, `pending → succeeded | expired | failed | canceled`, `succeeded → refunded`. `authorized` = fonds **réservés, pas encaissés** (capture manuelle) : ne livre rien avant `succeeded`. Un échec de **tentative** (`payment.failed`) ne change pas le statut : le client peut réessayer. **Un succès confirmé par le provider est toujours accepté**, même après `failed`/`expired` : l'argent reçu l'emporte.
- **Corrélation** : `Payment.TransactionID` (PSP reference Adyen, PaymentIntent Stripe, transaction Wave) relie les événements `refund.*` et `dispute.*` au paiement d'origine. Stocke-le sur `payment.succeeded`.

## Démarrage

```go
router := pay.NewRouter(waveClient, paydunyaClient, adyenClient, stripeClient).
    Route(pay.Currency("XOF"), "wave", "paydunya").   // fallback auto si Wave est indisponible
    Route(pay.Currency("EUR", "USD"), "adyen", "stripe").
    Default("stripe")

mux.Handle("POST /webhooks/{provider}", &pay.WebhookHandler{
    Resolve: func(r *http.Request) (pay.Provider, error) { return router.Provider(r.PathValue("provider")) },
    OnEvent: svc.HandlePaymentEvent, // rapide + idempotent (Event.ID unique)
})
```

`WebhookHandler` : 401 signature invalide, 503 si une re-vérification provider est impossible (`ErrTemporary`), 500 si ton `OnEvent` échoue (le provider rejoue), et répond `[accepted]` quand Adyen l'exige.

## Marketplace : payer les vendeurs

Deux modes, choisis automatiquement par `marketplace.Prepare` :

1. **Natif** (Stripe, Adyen) : le provider répartit *pendant* l'encaissement → `plan.Splits` va dans `CheckoutRequest.Splits`.
2. **Après encaissement** (Wave, PayDunya, transferts Stripe) : la plateforme encaisse tout puis reverse chaque vendeur → `plan.Transfers`, exécutés avec `marketplace.Execute` à la réception de `payment.succeeded`.

```go
plan, err := marketplace.Prepare(order, sellers, collectProvider, marketplace.Options{})
// plan.Mode == ModeNative → CheckoutRequest{Splits: plan.Splits}
// plan.Mode == ModeAfterCharge → après payment.succeeded :
results := marketplace.Execute(ctx, plan, providers, claim) // claim = INSERT ... ON CONFLICT DO NOTHING
```

Ordre de préférence : natif si supporté pour **ces** parts et si chaque vendeur a un compte chez le provider ; sinon reversement ; sinon `ErrNoSettlement`. Tu peux encaisser avec un provider et payer avec un autre (`Options.PayoutProvider`), par exemple encaisser par carte et verser en mobile money.

- **Commissions** : `Rule{Rate (points de base), Fixed, Min, Max}`, calcul entier arrondi, jamais supérieur au brut. Appliquée au brut **total** du vendeur sur la commande (le fixe n'est compté qu'une fois).
- **Grand livre** (`ledger.go`) : écritures `sale`, `fee`, `refund`, `refund_fee`, `dispute`, `dispute_reversal`, `payout`, `payout_reversed`, avec clés déterministes. Remboursements et litiges sont répartis entre vendeurs au prorata (plus fort reste : la somme est exacte). Politiques de commission au remboursement : `FeeRefundedProportionally` (défaut), `FeeKept`, `FeeRefunded`.
- **Solde disponible** : `Available(...)` applique un délai de sécurité (les crédits ne comptent qu'après N jours, les débits tout de suite). `ScheduledPayout` prépare un reversement périodique (moins de frais Wave en regroupant).

### Reversements : règles de sécurité

- **Wave** : idempotent (la clé dérive de `Reference`). Un retry après timeout ne paie pas deux fois. Wave prélève ses frais **en plus** du montant reçu (`Payout.Fee`). **Wave n'a aucun webhook de reversement** (sa liste d'événements ne contient que checkout, B2B/merchant reçus et remittance) : l'API est synchrone avec un statut `processing` possible. Suis-le avec `marketplace.WaitForPayout` (attente bornée avec backoff, juste après l'appel) et `marketplace.ReconcilePayouts` (cron sur les reversements `reserved`/`pending`/`ambiguous`, par id ou par `FindPayoutByReference`). Verdicts : `succeeded`, `failed` (→ recrédite le vendeur avec `PayoutReversedEntry`), `pending`, `not_found` (rejouable sans risque avec le même `PayoutRequest` sur Wave/Stripe), `unknown`. `Duplicate` signale plusieurs reversements pour une même référence : alerte un humain.
- **PayDunya (PER)** : aucune clé d'idempotence documentée. **Réserve la `Reference` en base avant l'appel** (`claim`) et ne rejoue jamais un reversement dont l'issue est inconnue : sur timeout/5xx l'erreur est non retryable et enveloppe `pay.ErrAmbiguous` → vérifie le tableau de bord, puis marque le reversement à la main. Pas de `GetPayout`. Compte bénéficiaire = alias de compte PayDunya. Il faut activer « Paiement Et Redistribution » dans l'application.
- **Stripe** : transferts Connect, clé d'idempotence `pay-payout-<Reference>`. Vérifie que Connect est disponible dans le pays de tes vendeurs.
- **Adyen** : splits natifs seulement ; pas de `Payouter`. Types de split utilisés : `BalanceAccount` (vendeur) et `Commission` (plateforme). **Non testé contre un compte Adyen for Platforms** : valide les types de split et la prise en charge des frais.

## Abonnements (`billing`)

Pensé pour Wave, PayDunya et Adyen Pay by Link, qui n'ont **pas de prélèvement automatique** : chaque période est une facture payée par un lien, émise quelques jours avant l'échéance et relancée si besoin.

```go
sub, _ := billing.New("sub1", "cus1", plan, time.Now())          // incomplete, ou trialing si plan.TrialDays > 0
sub, actions := sub.Evaluate(time.Now(), billing.DefaultPolicy()) // cron horaire, puis persiste `sub`
for _, a := range actions {
    switch a.Type {
    case billing.ActionIssueInvoice, billing.ActionSendReminder:
        co, _ := billing.Charge(ctx, router, a.Invoice, billing.ChargeOptions{...}) // envoie co.URL au client
    case billing.ActionExpire: // coupe l'accès
    }
}
// à payment.succeeded, si billing.ParseReference(e.Payment.Reference) est ok :
sub, applied, err := sub.ApplyPayment(e.Payment.Reference, e.Payment.Amount) // idempotent
```

- Périodes calculées **depuis l'ancre** (31 janvier + 1 mois = 28 février, + 2 mois = 31 mars) : pas de dérive. `Evaluate` est idempotent et rattrape un cron en panne.
- Calendrier par défaut : facture 3 jours avant l'échéance, relances à 0 / 2 / 5 jours, grâce de 7 jours (accès conservé), puis `expired`.
- **Un paiement n'est jamais perdu** : `ApplyPayment` sur un abonnement expiré renvoie `ErrExpired` ; rembourse, ou appelle `ApplyLatePayment` pour le réactiver (nouvelle `Epoch`, références neuves).
- Les abonnements natifs Stripe/Adyen (tokenisation) ne sont pas exposés.

### Changer de plan (`ChangePlan`)

```go
sub, invoice, err := sub.ChangePlan(time.Now(), business, billing.ChangeOptions{}) // Timing: Auto
```

- **Immédiat** (upgrade, `TimingAuto` quand le nouveau plan coûte plus cher *par jour*) : le temps **non utilisé** de l'ancien plan devient un crédit (`prix × restant/total`, entiers, arrondi au plus proche), déduit de la première facture du nouveau plan. Exemple : Pro 15 000 F/mois, changement au jour 11 sur 31 → crédit 10 161 F, Business 30 000 F → facture de **19 839 F**. Chaque changement immédiat **démarre une nouvelle phase** ancrée à l'instant du changement (nouvelle `Epoch`), ce qui gère aussi les changements d'intervalle (mensuel → annuel).
- **L'abonné reste sur son ancien plan jusqu'au paiement** de cette facture (sans carte enregistrée, on ne monte pas un client en gamme avant qu'il ait payé). `ApplyPayment` sur la référence de la facture bascule le plan. Non payée sous `Policy.ChangeTTL` (48 h) : `ActionChangeExpired`, il reste sur son plan ; un paiement tardif donne `ErrNoPendingChange` (rembourse, ou refais le changement).
- Si le crédit couvre **tout** le nouveau prix (downgrade immédiat), le changement s'applique tout de suite sans paiement, et le surplus reste en **solde de crédit** déduit des factures suivantes (`ActionPaidByCredit` quand une facture tombe à zéro).
- **Fin de période** (downgrade par défaut) : aucun prorata, aucun remboursement ; le plan change automatiquement dans `Evaluate`, juste avant la facture suivante, **sans coupure d'accès** (`Carry`).
- Pendant l'essai : le plan est simplement remplacé. Refusé si une facture est en attente (`ErrInvoiceOutstanding`), si une annulation est programmée, si la devise change, ou si la couverture est terminée.
- Pas de remboursement automatique d'un crédit résiduel : si tu préfères rembourser plutôt que garder un solde, fais-le avec `pay.Refunder`.

## Client TypeScript (`client-ts/` + `payhttp/`)

Côté Go, deux handlers à monter :

```go
mux.Handle("POST /api/pay/checkouts", payhttp.CheckoutHandler(router, resolve))
mux.Handle("GET /api/pay/payments/{provider}/{id}", payhttp.PaymentHandler(router, authorize))
```

**Le navigateur n'envoie jamais un prix** : il envoie une intention (`{"orderId":"42"}`) et ton `resolve` relit la commande, vérifie le propriétaire et décide du montant. `PaymentHandler` **exige** un `authorize` (sinon `panic` au démarrage) : sans lui, n'importe qui lirait n'importe quel paiement. Les messages d'erreur des providers ne sortent jamais vers le client.

```ts
import { createPayClient } from "@noobmaisfier/pay-client";
const pay = createPayClient({ baseUrl: "/api/pay", credentials: "include" });

const checkout = await pay.createCheckout({ orderId });
pay.redirectToCheckout(checkout);            // refuse tout ce qui n'est pas https

// au retour de la page de paiement :
const payment = await pay.waitForPayment("wave", checkout.id); // polling avec backoff, tolère les pannes passagères
```

Hooks React optionnels : `usePayment(client, provider, id)` et `useCheckout(client)` (`@noobmaisfier/pay-client/react`). Le contrat JSON est vérifié des deux côtés avec les mêmes fixtures (`contract/`). Le polling n'est qu'une commodité d'affichage : seul le webhook fait foi pour livrer une commande.

## Points d'attention par provider

**Wave** — La page `success_url` ne prouve pas le paiement. Aucun webhook à l'expiration et événements possiblement perdus/doublés/désordonnés : garde un job de **réconciliation** (`GetPayment`). Passe le corps **brut** à `ParseWebhook`. Réponse attendue en moins de 5 s. Redirige dans le navigateur, jamais en webview.

**PayDunya** — L'IPN n'est pas signé (SHA-512 statique de ta clé maître) : chaque IPN est **revérifié via `confirm`** par défaut. `Event.ID = <token>:<statut>`. `Reference` voyage dans `custom_data`. XOF uniquement. Pas de remboursement ni de recherche par référence.

**Stripe** — Split natif = destination charge (un vendeur) avec `application_fee_amount` ; plusieurs vendeurs → transferts. Les événements `refund.*` peuvent arriver en double : déduplique sur `Refund.ID`.

**Adyen** — Réponse `[accepted]` obligatoire (le handler la gère), plusieurs événements par requête (`BatchParser`), HMAC vérifié sur **chaque** notification y compris ignorées. `Payment.ID` = PSP reference (pas l'id du lien) : corrèle via `Reference`. Pas de webhook à l'expiration d'un lien.  Litiges : `NOTIFICATION_OF_CHARGEBACK`/`CHARGEBACK` → `dispute.opened` (`CHARGEBACK` = fonds débités), `CHARGEBACK_REVERSED` → `dispute.won`, `SECOND_CHARGEBACK` → `dispute.lost`. À vérifier : devises (XOF ?) et moyens de paiement activés sur ton compte.

**Adyen, capture manuelle** — `adyen.Config{ManualCapture: true}` crée les liens avec `manualCapture=true` : `AUTHORISATION` donne alors `payment.authorized` (statut `authorized`, **fonds réservés, rien encaissé**), et seul le webhook `CAPTURE` donne `payment.succeeded`. Active `CAPTURE` dans Customer Area → Webhooks. `Capture(ctx, CaptureRequest{PaymentID: <PSP reference>, Amount, Reference})` : le montant est **obligatoire** (Adyen n'accepte pas de capture sans montant, et deviner le total capturerait le mauvais) et `Reference` sert d'idempotence ; une capture **partielle annule le reste** de l'autorisation sauf captures partielles multiples activées sur ton compte. `Void` annule l'autorisation (`CANCELLATION` → `payment.canceled`), `EXPIRE` → `payment.expired`. `CAPTURE_FAILED` peut arriver **après** un `CAPTURE` réussi (et Adyen retente seul les échecs techniques pendant ~10 jours ouvrés) : il donne `payment.capture_failed`, le statut ne bouge pas, **alerte-toi et ne livre pas**. Pour mélanger automatique et manuel, crée deux clients (`Config.Name` : `"adyen"` et `"adyen-manual"`) avec un endpoint webhook chacun. `CANCEL_OR_REFUND` (résultat de `Refund(psp, nil)`) est lu via `additionalData["modification.action"]` : si la clé est absente, l'événement est ignoré plutôt que deviné. Le webhook de modification désigne le paiement par `originalReference` : corrèle via `Payment.TransactionID`.

## Dev

```bash
go test ./...                                   # cœur, billing, marketplace, payhttp, Wave, PayDunya
(cd providers/stripe && go mod tidy && go test ./...)
(cd providers/adyen  && go mod tidy && go test ./...)
(cd client-ts && npm install && npm test)        # 23 tests, contrat partagé avec Go
```

`providers/stripe` et `providers/adyen` dépendent du cœur publié `github.com/noobmaisfier/pay v0.1.1` (plus de `replace`). Pour modifier le cœur et un provider en même temps, utilise un `go.work` local (`go work init . providers/stripe providers/adyen`) ou un `replace` temporaire non commité.

## Pas encore fait

- Abonnements natifs avec tokenisation (Stripe/Adyen) : seuls les paiements par lien sont gérés.
- Remboursement automatique d'un crédit résiduel après un changement de plan.
- Capture manuelle pour Stripe (Adyen seulement).
- Orange Money, CinetPay.
- **Aucun adapter n'a été exécuté contre l'API réelle de son provider** (je n'avais pas de clés) ; les tests s'appuient sur les docs, les SDK officiels et des serveurs HTTP factices. Les points que je n'ai pas pu vérifier sont signalés dans leurs sections (splits Adyen for Platforms, clé `modification.action`).
