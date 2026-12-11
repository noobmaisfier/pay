# pay : documentation complète

> Lib Go de paiement flexible pour SaaS et marketplaces. Un cœur sans dépendance, des adapters (Wave, PayDunya, Stripe, Adyen), des briques pures (commissions, grand livre, abonnements avec prorata) et un client TypeScript. Elle ne touche JAMAIS à ta base de données et n'envoie aucun message : ton app persiste (qlx) et notifie.

<!-- Fichier généré par tools/gen_llms_full.py à partir du code (signatures, extraits compilés, SQL, contrat JSON). Ne pas éditer à la main : édite tools/llms_template.md puis relance le script. -->

Module Go : `github.com/noobmaisfier/pay` (Go ≥ 1.27.5). Paquet npm : `@noobmaisfier/pay-client`. Version : 0.1.1.
Statut : **aucun adapter n'a été exécuté contre l'API réelle de son provider.** Les tests s'appuient sur les docs des providers, leurs SDK officiels et des serveurs HTTP factices. Les points non vérifiés sont listés en section « Limites ».

## Table des matières

{{toc}}

## 1. Ce que fait la lib, et ce qu'elle ne fait pas

Elle fait :
- **Encaisser** par redirection vers une page de paiement hébergée (checkout), avec routage par devise et basculement automatique entre providers.
- **Recevoir des webhooks** vérifiés (signature) et normalisés en un seul type `Event`, avec clés d'idempotence déterministes.
- **Après le paiement** : remboursements, litiges (chargebacks), capture manuelle (Adyen), expiration.
- **Marketplace** : commissions, répartition entre vendeurs (split natif du provider, sinon reversement après encaissement), grand livre à écritures idempotentes, réconciliation des reversements.
- **Abonnements** par lien de paiement (pour les providers sans prélèvement automatique) : facturation, relances, délai de grâce, essai, annulation, changement de plan avec prorata.
- **Client TypeScript** et handlers HTTP prêts à monter.

Elle ne fait PAS :
- Aucune base de données, aucun ORM, aucun « repository ». Elle renvoie des valeurs (`Event`, `Entry`, `Subscription`) ; tu les persistes avec tes requêtes qlx.
- Aucun envoi d'email/SMS/WhatsApp (les liens de paiement et relances sont à envoyer par ton app).
- Aucun ordonnanceur : tu appelles `Evaluate`, `ReconcilePayouts`, etc. depuis tes propres crons.
- Aucune authentification : `payhttp` te demande de la fournir (`resolve`, `authorize`).
- Pas d'abonnements natifs avec tokenisation de carte (Stripe/Adyen), pas de capture manuelle Stripe, pas d'Orange Money ni de CinetPay.

## 2. Règles à suivre pour écrire du code avec cette lib

Ces règles évitent les erreurs qui coûtent de l'argent. Un assistant qui génère du code avec `pay` doit les appliquer sans qu'on les lui demande.

**Toujours**
1. **Le montant vient du serveur.** Le navigateur envoie une intention (`{"orderId":"42"}`), jamais un prix. Le `CheckoutResolver` relit la commande dans la base et vérifie le propriétaire.
2. **Passe le corps BRUT** à `ParseWebhook` / `WebhookHandler`. Un JSON re-sérialisé invalide les signatures (Wave, Stripe, Adyen).
3. **Mets `Event.ID` sous contrainte `UNIQUE`** (`PRIMARY KEY (provider, event_id)`) et ignore les doublons : les providers garantissent « au moins une fois », jamais l'ordre.
4. **Ne livre qu'à `payment.succeeded`.** `payment.authorized` = fonds réservés mais pas encaissés (capture manuelle). La page `success_url` ne prouve rien. Le polling du client TypeScript est une commodité d'affichage.
5. **Stocke `Payment.TransactionID`** à `payment.succeeded` : c'est la clé qui relie les remboursements et litiges (`refund.*`, `dispute.*`) au paiement d'origine.
6. **Réserve la `Reference` d'un reversement en base AVANT de payer** (`INSERT ... ON CONFLICT DO NOTHING`), via le `claim` de `marketplace.Execute`.
7. **Traite `pay.ErrAmbiguous` comme « issue inconnue »** : ne rejoue pas, vérifie chez le provider, marque `ambiguous`.
8. **Montants en entiers** (`pay.Money{Amount, Currency}`), unités minimales de la devise. XOF n'a pas de décimales. Aucun `float`.
9. **Persiste l'état d'un abonnement et ses actions dans la même transaction**, puis envoie les liens (outbox). `Evaluate` est idempotent.
10. **Un paiement reçu ne se perd jamais** : `billing.ErrExpired` et `billing.ErrNoPendingChange` signalent de l'argent encaissé que tu dois rembourser ou appliquer.
11. **Rends l'`authorize` obligatoire** sur `payhttp.PaymentHandler` (le constructeur panique sans lui).
12. **Utilise des identifiants globalement uniques, de préférence des UUID v7**, pour les commandes, vendeurs, clients et abonnements. Les clés d'idempotence les contiennent (`sale:<commande>:<vendeur>`, `po:<commande>:<vendeur>`, `sub_<id>_<epoch>_<n>`) : des numéros par tenant (`1001`) entreraient en collision entre tenants, et `ON CONFLICT DO NOTHING` cacherait la perte (une vente ou un reversement ignoré en silence).

**Jamais**
1. Ne fais pas confiance à un montant, une devise ou un vendeur venant du client.
2. N'ignore pas silencieusement une capacité manquante : un provider qui ne sait pas faire quelque chose renvoie `pay.ErrUnsupported`. Propage l'erreur.
3. N'invente pas d'interface « repository » autour de la lib : la persistance est de la responsabilité de l'app (qlx).
4. Ne rejoue pas automatiquement un reversement PayDunya (aucune idempotence côté provider).
5. Ne traite pas un `payment.failed` comme un échec définitif : c'est une **tentative** échouée, le client peut réessayer. L'échec définitif est `payment.expired` (ou `canceled`).
6. N'utilise pas `Payment.Status` des événements `refund.*` / `dispute.*` : il est vide, lis `Event.Refund` / `Event.Dispute` et `Payment.TransactionID`.
7. Ne mets pas de clés API dans le navigateur ni dans le paquet TypeScript : le client n'en a aucune.

## 3. Installation et organisation des modules

| Chemin d'import | Module Go | Dépendances externes |
|---|---|---|
| `github.com/noobmaisfier/pay` (cœur) | principal | aucune (stdlib) |
| `.../pay/billing`, `.../pay/marketplace`, `.../pay/payhttp` | principal | aucune |
| `.../pay/providers/wave`, `.../pay/providers/paydunya` | principal | aucune (HTTP direct) |
| `.../pay/providers/stripe` | module séparé | `stripe-go/v87` (SDK officiel) |
| `.../pay/providers/adyen` | module séparé | `adyen-go-api-library/v21` (SDK officiel) |

Stripe et Adyen sont des modules séparés pour que les apps qui ne les utilisent pas ne tirent pas leurs SDK.

```bash
go get github.com/noobmaisfier/pay
go get github.com/noobmaisfier/pay/providers/stripe   # seulement si tu l'utilises
go get github.com/noobmaisfier/pay/providers/adyen    # seulement si tu l'utilises
npm install @noobmaisfier/pay-client                   # client TypeScript (React optionnel)
```

Dans le dépôt source, `providers/stripe/go.mod` et `providers/adyen/go.mod` dépendent du cœur publié (`github.com/noobmaisfier/pay v0.1.0`), sans `replace`. Pour modifier le cœur et un provider en même temps, utilise un `go.work` local (`go work init . providers/stripe providers/adyen`) plutôt qu'un `replace` commité.

Variables d'environnement usuelles (aucune n'est lue par la lib : c'est ton code qui les passe aux `Config`) :
`WAVE_API_KEY`, `WAVE_SIGNING_SECRET`, `WAVE_WEBHOOK_SECRET`, `PAYDUNYA_MASTER_KEY`, `PAYDUNYA_PRIVATE_KEY`, `PAYDUNYA_TOKEN`, `STRIPE_SECRET_KEY`, `STRIPE_WEBHOOK_SECRET`, `ADYEN_API_KEY`, `ADYEN_HMAC_KEY`.

## 4. Concepts fondamentaux

### 4.1 Money

`pay.Money{Amount int64, Currency string}` : unités minimales (centimes pour EUR, francs pour XOF). `Currency` en majuscules (ISO 4217). Constructeurs : `pay.New(amount, "xof")` (normalise la casse), `pay.XOF(5000)`, `pay.EUR(1050)`.
Décimales : zéro pour XOF, XAF, XPF, KMF, DJF, GNF, BIF, RWF, UGX, JPY, KRW, VND, CLP, PYG, VUV ; trois pour BHD, IQD, JOD, KWD, LYD, OMR, TND ; deux pour le reste.
`Money.Decimal()` donne la chaîne décimale (`"1000"` pour 1000 XOF, `"10.50"` pour `EUR(1050)`), format attendu par Wave. `pay.ParseDecimal("10.5", "EUR")` fait l'inverse.

### 4.2 Reference, Checkout, Payment

- `CheckoutRequest.Reference` : **ton** identifiant (commande, facture, `sub_...`). Obligatoire, ≤ 255 caractères, **unique entre tenants** (UUID v7 recommandé). Elle revient dans `Event.Payment.Reference` (selon les provider, voir 4.7).
- `CheckoutRequest` : `Reference`, `Amount`, `Description`, `SuccessURL`, `CancelURL` (obligatoires), `CustomerEmail`, `RestrictToPhone` (E.164, Wave), `Metadata`, `IdempotencyKey`, `Splits`.
- `Checkout{Provider, ID, URL, ExpiresAt}` : redirige le client vers `URL`. `ID` sert à `GetPayment` / `Expire`.
- `Payment{Provider, ID, Reference, Amount, Status, FailureCode, FailureMessage, TransactionID, CreatedAt, PaidAt}`. Les champs inconnus sont vides/zéro.

### 4.3 Statuts

| De | Vers (transitions valides de `Status.CanTransitionTo`) |
|---|---|
| `pending` | `authorized`, `succeeded`, `failed`, `expired`, `canceled` |
| `authorized` | `succeeded`, `canceled`, `expired` |
| `failed`, `expired`, `canceled` | `succeeded` seulement |
| `succeeded` | `refunded` |
| `refunded` | aucune |

Règle « l'argent reçu l'emporte » : un succès confirmé par le provider est toujours accepté, même après `failed`, `expired` ou `canceled` (un paiement réellement encaissé ne doit pas disparaître parce qu'une notification est arrivée en retard).
`Status.Final()` est faux pour `pending` et `authorized`, vrai pour les autres.
Un `payment.failed` n'est PAS une transition : le statut reste `pending`. Pour appliquer un événement de façon sûre : `UPDATE ... SET status = $new WHERE ... AND status IN (<états dont la transition est valide>)`.

### 4.4 Événements

`Event{ID, Provider, Type, Payment, Refund, Dispute, Raw}`. `Raw` est le corps brut (à archiver en `jsonb`).

| `Event.Type` | Signification | `Payment.Status` | À lire |
|---|---|---|---|
| `payment.succeeded` | encaissé | `succeeded` | `Payment` (Reference, Amount, TransactionID, PaidAt) |
| `payment.authorized` | fonds réservés, pas encaissés (capture manuelle) | `authorized` | `Payment.TransactionID` pour `Capture` |
| `payment.failed` | tentative échouée, le client peut réessayer | `pending` | `FailureCode`, `FailureMessage` |
| `payment.expired` | non payé à temps / autorisation expirée | `expired` | |
| `payment.canceled` | autorisation annulée avant capture | `canceled` | |
| `payment.capture_failed` | capture échouée, même APRÈS un `succeeded` | `authorized` (ne bouge pas) | alerte, ne livre pas |
| `refund.succeeded`, `refund.failed` | remboursement | vide | `Event.Refund`, `Payment.TransactionID` |
| `dispute.opened`, `dispute.won`, `dispute.lost` | litige / chargeback | vide | `Event.Dispute`, `Payment.TransactionID` |

`Dispute{ID, Amount, Reason, Status (open|won|lost), FundsWithdrawn, RespondBy}`. `FundsWithdrawn` vrai = le provider a déjà débité ton solde : reprends le montant au vendeur.

### 4.5 Erreurs

Sentinelles (à tester avec `errors.Is`) :

| Erreur | Sens | Que faire |
|---|---|---|
| `pay.ErrUnsupported` | capacité non supportée par ce provider (ou ces parts) | choisis un autre provider/mode ; ne l'ignore pas |
| `pay.ErrInvalidSignature` | webhook non authentique | 401 (fait par `WebhookHandler`) |
| `pay.ErrIgnoredEvent` | événement valide mais non géré | 200 sans traitement |
| `pay.ErrNotFound` | ressource inconnue du provider | |
| `pay.ErrNoProvider` | aucune règle du routeur ne matche | configure `Default(...)` |
| `pay.ErrTemporary` | échec transitoire en traitant un webhook (re-vérification impossible) | 503, le provider rejoue s'il le supporte |
| `pay.ErrAmbiguous` | issue inconnue d'un appel qui déplace de l'argent | NE REJOUE PAS, vérifie le provider |

`*pay.Error{Provider, Code, Message, HTTPStatus, Retryable, Err}` : erreur normalisée des providers. `Retryable` vrai pour réseau, 429, 5xx ; jamais pour une validation. Le `Router` ne bascule sur le provider suivant QUE sur une `*pay.Error` retryable.

### 4.6 Clés d'idempotence (toutes déterministes)

| Quoi | Clé | Où la mettre en `UNIQUE` |
|---|---|---|
| Événement webhook | `Event.ID` | `(provider, event_id)` |
| Écriture du grand livre | `marketplace.Entry.Key` | `ledger_entries.key` |
| Reversement | `PayoutRequest.Reference` | `payouts.reference` |
| Facture d'abonnement | `billing.Reference(id, epoch, période)` = `sub_<id>_<epoch>_<n>` | via `CheckoutRequest.Reference` |

`Event.ID` par provider : Wave = id de l'événement ; PayDunya = `<token>:<statut>` (l'IPN n'a pas d'id) ; Stripe = id `evt_...` ; Adyen = `<pspReference>:<eventCode>:<success>`.
Clés côté provider : Wave dérive un UUID de `Reference` (`sha256("pay/wave/payout/"+ref)`) ; Stripe utilise `pay-payout-<Reference>` ; Adyen `pay-capture:<Reference>` et `pay-void:<Reference>` (bornées à 64 caractères par sha256 hex si plus longues) ; PayDunya n'en a aucune.

### 4.7 Corrélation : quel champ identifie quoi

| Provider | `Checkout.ID` | `Payment.ID` | `Payment.Reference` | `Payment.TransactionID` |
|---|---|---|---|---|
| Wave | `cos-...` | `cos-...` | `client_reference` (peut manquer sur `payment.failed`) | `transaction_id` |
| PayDunya | token de facture | token | `custom_data.pay_reference` | vide |
| Stripe | `cs_...` | `cs_...` | `client_reference_id` | PaymentIntent `pi_...` (et sur `refund.*`/`dispute.*`, vide `Reference`) |
| Adyen | id du lien `PL...` | **PSP reference** (événements) | `merchantReference` | PSP reference ; pour capture/annulation/remboursement/litige = `originalReference` |

À retenir : pour Adyen, `Checkout.ID` (id du lien) ≠ `Payment.ID` (PSP reference) ; corrèle les événements via `Payment.Reference`, puis stocke `TransactionID`. Pour `refund.*` / `dispute.*`, corrèle toujours via `Payment.TransactionID` (stocké à `payment.succeeded`).

## 5. Le cœur : routeur, webhooks, interfaces de capacités

### 5.1 Interfaces de capacités

Un provider implémente `pay.Provider` (`Name`, `CreateCheckout`, `GetPayment`, `ParseWebhook`) et, selon ce qu'il sait faire, des interfaces optionnelles détectées par assertion de type : `if rf, ok := p.(pay.Refunder); ok { ... }`.

| Interface | Méthode | Wave | PayDunya | Stripe | Adyen |
|---|---|---|---|---|---|
| `Refunder` | `Refund(ctx, paymentID, *Money)` | total seulement | – | ✓ | ✓ (PSP reference) |
| `Expirer` | `Expire(ctx, id)` | ✓ | – | ✓ | ✓ (lien) |
| `ReferenceFinder` | `FindByReference` | ✓ | – | – | – |
| `NativeSplitter` | `CanSplit(splits)` | – | – | ✓ (un vendeur) | ✓ (plusieurs) |
| `Payouter` | `Payout`, `GetPayout` | ✓ | ✓ (sans `GetPayout`) | ✓ (transferts) | – |
| `PayoutFinder` | `FindPayoutByReference` | ✓ | – | – | – |
| `Capturer` | `Capture(ctx, CaptureRequest)` | – | – | – | ✓ |
| `Voider` | `Void(ctx, paymentID, reference)` | – | – | – | ✓ |
| `BatchParser` | `ParseWebhookBatch` (plusieurs événements) | – | – | – | ✓ |
| `WebhookResponder` | `WebhookAck()` (corps de réponse imposé) | – | – | – | ✓ (`[accepted]`) |

### 5.2 Router

`pay.NewRouter(providers...)`, puis `.Route(match, providerNames...)` et `.Default(providerNames...)`. `pay.Currency("XOF", "EUR")` fournit un `match` par devise. `router.Provider(name)` retrouve un provider (pour `GetPayment`, `Refund`, webhooks...).

`router.CreateCheckout(ctx, req)` :
1. valide la requête (`Validate`, y compris la cohérence des `Splits`) ;
2. évalue les règles dans l'ordre : la **première qui matche** gagne ;
3. essaie ses providers dans l'ordre ; passe au suivant **uniquement** sur une `*pay.Error` `Retryable` (réseau, 429, 5xx) tant que le `ctx` est vivant ; toute autre erreur est renvoyée telle quelle (pas de masquage par un fallback) ;
4. si `req.Splits` est non vide, saute les providers qui ne sont pas `NativeSplitter` ou pour qui `CanSplit` est faux (compté comme `ErrUnsupported`) ;
5. aucune règle ne matche → `pay.ErrNoProvider`.

Multi-tenant : crée un `Router` par tenant avec les credentials du marchand, et garde-le en cache côté app.

### 5.3 WebhookHandler

`pay.WebhookHandler{Resolve, OnEvent, MaxBody, Logger}` est un `http.Handler` unique pour tous les providers (`POST /webhooks/{provider}`).

| Situation | Réponse |
|---|---|
| méthode ≠ POST | 405 |
| corps > `MaxBody` (défaut 1 Mio) | 413 |
| `Resolve` échoue (provider inconnu) | 404 |
| `ErrInvalidSignature` | 401 |
| `ErrIgnoredEvent` | 200 (avec `[accepted]` pour Adyen) |
| `ErrTemporary` | 503 |
| autre erreur de parsing | 400 |
| `OnEvent` renvoie une erreur | 500 (le provider rejoue) ; pour un lot, les événements suivants ne sont pas traités et le tout sera rejoué |
| succès | 200 (avec `[accepted]` pour Adyen) |

`OnEvent` doit être **rapide** (Wave exige une réponse en moins de 5 s) et **idempotent** (voir 4.6). Si le provider implémente `BatchParser` (Adyen), `OnEvent` est appelé pour chaque événement de la requête, dans l'ordre.

Référence complète de l'API du cœur : annexe A.1.

## 6. Providers

### 6.0 Choisir et comparer

| | Wave | PayDunya | Stripe | Adyen |
|---|---|---|---|---|
| Devises acceptées par l'adapter | celles de Wave (XOF…) | **XOF seulement** | toutes celles de Stripe | toutes celles d'Adyen (à vérifier : XOF ?) |
| Checkout | session hébergée | facture hébergée | Checkout Session | Pay by Link |
| Remboursement | total seulement | non | total ou partiel | total (refund-or-cancel) ou partiel |
| Split dans le paiement | non | non | un vendeur (destination charge) | plusieurs vendeurs (Platforms) |
| Reversement après encaissement | Payout (idempotent) | PER (non idempotent) | transferts Connect (idempotent) | non |
| Capture manuelle | non | non | non | oui |
| Événements remboursement/litige | non | non | oui | oui |
| Authenticité webhook | HMAC `Wave-Signature` ou secret partagé | hash statique + re-vérification `confirm` | `Stripe-Signature` | HMAC par notification + Basic auth optionnel |

`Refund(paymentID, amount)` n'attend pas le même identifiant partout :

| Provider | `paymentID` | `amount` |
|---|---|---|
| Wave | id du checkout (`cos-...`) | `nil` obligatoire, sinon `ErrUnsupported` (remboursement total uniquement) |
| Stripe | id de la Checkout Session (`cs_...`) ; l'adapter retrouve le PaymentIntent | `nil` = total ; sinon la devise doit être celle du paiement |
| Adyen | **PSP reference** (`Payment.TransactionID`) | `nil` = « refund or cancel » total ; sinon remboursement partiel d'un paiement capturé. Asynchrone |

### 6.1 Wave

API REST directe, stdlib uniquement (Wave n'a pas de SDK Go officiel). Endpoints utilisés : `POST /v1/checkout/sessions`, `GET /v1/checkout/sessions/{id}`, `GET /v1/checkout/sessions/search`, `POST .../refund`, `POST .../expire`, `POST /v1/payout`, `GET /v1/payout/{id}`, `GET /v1/payouts/search`.

`CheckoutRequest` → Wave : `Reference` → `client_reference` ; `Amount` → `amount` (chaîne décimale) + `currency` ; `SuccessURL` → `success_url` et `CancelURL` → `error_url` (**https obligatoire**) ; `RestrictToPhone` → `restrict_payer_mobile`. Ignorés : `Description`, `Metadata`, `IdempotencyKey`, `CustomerEmail`. `Splits` non vide → `ErrUnsupported`. Redirige dans le **navigateur**, jamais en webview.

Authenticité du webhook (détectée d'après les en-têtes) : soit `Wave-Signature: t=<timestamp>,v1=<hmac>` avec `hmac = HMAC-SHA256(secret, timestamp + corps brut)` en hexadécimal (tolérance d'horloge 5 min par défaut ; plusieurs `v1` acceptés pendant une rotation de secret), soit `Authorization: Bearer <secret partagé>` (comparaison à temps constant). Avec `SigningSecret`, les requêtes sortantes sont aussi signées.

| Événement Wave | → `Event.Type` | Notes |
|---|---|---|
| `checkout.session.completed` | `payment.succeeded` | `PaidAt` = `when_completed`, `TransactionID` = `transaction_id` |
| `checkout.session.payment_failed` | `payment.failed` | statut reste `pending` ; `Amount` et `Reference` peuvent être absents ; `FailureCode/Message` = `last_payment_error` |
| `merchant.payment_received`, `b2b.*`, `remittance.*`, test | ignoré (`ErrIgnoredEvent`) | |

Statut via `GetPayment` : `payment_status=succeeded` → `succeeded` ; sinon `checkout_status=expired` → `expired` ; `payment_status=cancelled` → `failed` ; sinon `pending`.

Pièges :
- **Aucun webhook à l'expiration d'un checkout**, et des événements peuvent être perdus, doublés ou désordonnés : garde un job de **réconciliation** qui relit les paiements `pending` avec `GetPayment` (ou `FindByReference`).
- La page `success_url` ne prouve pas le paiement.
- Réponse webhook attendue en moins de 5 s.
- `Refund` : total seulement. `Expire` : erreur si le checkout est déjà complété ou expiré.

**Reversements (Payout API)** : `Payout(ctx, PayoutRequest)` → `POST /v1/payout`. Le bénéficiaire reçoit exactement `Amount` ; **Wave prélève ses frais EN PLUS sur ton solde** (`Payout.Fee`). `Recipient.Account` doit être un numéro E.164 (`+221...`) du même pays que ton wallet. `Description` est tronquée à 40 caractères. Idempotent : la clé d'idempotence est dérivée de `Reference`, donc un retry après timeout ne paie pas deux fois. L'API est synchrone avec un statut `processing` possible ; statuts : `processing` → `pending`, `succeeded`, `failed` (`reversed` n'est pas documenté mais est traduit). **Wave n'a AUCUN webhook de reversement** : sa liste d'événements ne contient que checkout, B2B/merchant reçus et remittance. Suis un reversement par `GetPayout`, `FindPayoutByReference`, `marketplace.WaitForPayout` et `marketplace.ReconcilePayouts` (section 7.6).

### 6.2 PayDunya

API REST directe, stdlib uniquement. Endpoints : `/api/v1/checkout-invoice/create`, `/checkout-invoice/confirm/{token}`, `/direct-pay/credit-account` ; `Config.Sandbox` bascule sur `/sandbox-api/v1`. Authentification par trois en-têtes (`PAYDUNYA-MASTER-KEY`, `PAYDUNYA-PRIVATE-KEY`, `PAYDUNYA-TOKEN`). Succès = `response_code == "00"`, quel que soit le statut HTTP.

`CheckoutRequest` → PayDunya : **XOF uniquement** (sinon erreur). `Reference` → `custom_data.pay_reference` (PayDunya n'a pas de champ référence) ; `Metadata` → `custom_data` ; `Description` → `invoice.description` ; `CustomerEmail` → `invoice.customer.email` ; `SuccessURL` → `actions.return_url` (PayDunya ajoute `?token=...`) ; `CancelURL` → `actions.cancel_url` ; `Config.CallbackURL` → `actions.callback_url` (endpoint IPN) ; `Config.StoreName` → `store.name` (obligatoire). Ignorés : `RestrictToPhone`, `IdempotencyKey`. `Splits` → `ErrUnsupported`. Pas de date d'expiration renvoyée (PayDunya annule seul une facture impayée après 24 h).

**IPN (webhook)** : `POST application/x-www-form-urlencoded`, clés `data[...]`, **sans identifiant d'événement et sans vraie signature**. Il contient `data[hash]` = SHA-512 hexadécimal de ta clé maître : une valeur **statique**, rejouable si elle fuite. Par défaut l'adapter vérifie le hash (comparaison à temps constant, insensible à la casse), puis **relit la facture via `confirm`** et ne croit que cette réponse (un IPN forgé avec un hash fuité et un faux statut est donc écarté). `Config.SkipIPNConfirm` désactive cette re-vérification (déconseillé). Si `confirm` est injoignable (timeout `ConfirmTimeout`, défaut 4 s) : `ErrTemporary` → 503. `Event.ID` = `<token>:<statut>`.

| Statut PayDunya | → `Event.Type` | `Payment.Status` |
|---|---|---|
| `completed` | `payment.succeeded` | `succeeded` |
| `cancelled` / `canceled` | `payment.expired` | `expired` |
| `failed` | `payment.failed` (tentative) | `pending` |
| `pending` | ignoré | |

Via `GetPayment` : même table (`failed` et `pending` donnent `pending`). `Payment.TransactionID` est vide. Pas d'API de remboursement ni de recherche par référence dans la doc : ni `Refunder` ni `ReferenceFinder`.

**Redistribution (PER)** : `Payout` → `POST /direct-pay/credit-account` avec `account_alias` (email ou numéro du compte PayDunya du bénéficiaire) et `amount` (XOF). Gratuit et immédiat. Prérequis : activer « Paiement Et Redistribution » dans la configuration de l'application PayDunya. **Aucune clé d'idempotence** : réserve la `Reference` en base avant l'appel ; sur timeout/5xx l'erreur est non retryable et enveloppe `pay.ErrAmbiguous` (ne rejoue pas, vérifie le tableau de bord). Un refus explicite (`response_code` ≠ `00`) n'est PAS ambigu : corrige et rejoue. `GetPayout` renvoie `ErrUnsupported`.

### 6.3 Stripe

SDK officiel `stripe-go/v87`, module séparé. Checkout Session en mode `payment`.

`CheckoutRequest` → Stripe : `Reference` → `client_reference_id` ; `Amount` → ligne `price_data` (devise en minuscules, `unit_amount`) dont le nom produit est `Description` (sinon `Reference`) ; `Metadata` + `pay_reference` posés sur la session ET sur `payment_intent_data.metadata` ; `CustomerEmail` ; `IdempotencyKey` → en-tête d'idempotence Stripe.

Authenticité : `Stripe-Signature` (tolérance 5 min par défaut ; l'incompatibilité de version d'API du compte est ignorée, seuls des champs stables sont lus).

| Événement Stripe | → `Event.Type` | Notes |
|---|---|---|
| `checkout.session.completed` avec `payment_status` `paid` ou `no_payment_required` | `payment.succeeded` | `TransactionID` = PaymentIntent |
| `checkout.session.completed` non payé (moyen asynchrone) | ignoré | on attend `async_payment_succeeded` |
| `checkout.session.async_payment_succeeded` | `payment.succeeded` | |
| `checkout.session.async_payment_failed` | `payment.failed` | tentative, statut `pending` |
| `checkout.session.expired` | `payment.expired` | |
| `refund.created`, `refund.updated` | `refund.succeeded` (statut `succeeded`) / `refund.failed` (`failed`, `canceled`) | `pending` ignoré ; **déduplique sur `Refund.ID`** (plusieurs événements par remboursement) |
| `charge.dispute.created` | `dispute.opened` | `FundsWithdrawn` vrai sauf statut `warning_*` (simple demande d'information) ; `RespondBy` = `evidence_details.due_by` |
| `charge.dispute.closed` | `dispute.won` / `dispute.lost` | `warning_closed` et autres ignorés |

Pour `refund.*` et `dispute.*`, `Payment.TransactionID` = PaymentIntent (sinon id du charge) et `Payment.Reference` est vide.

**Split natif** : `CanSplit` est vrai pour **un seul vendeur** (+ au plus une part plateforme) : destination charge avec `transfer_data[destination]` = `Account` du vendeur et `application_fee_amount` = part plateforme. Prérequis : compte connecté Stripe Connect (`acct_...`) ; vérifie que Connect est disponible dans le pays de tes vendeurs. **Plusieurs vendeurs** : pas de split natif, utilise `Payout` (transferts « separate charges and transfers »). `Payout` : `Recipient.Account` doit commencer par `acct_` ; `Metadata["transfer_group"]` renseigne le groupe de transfert ; clé d'idempotence `pay-payout-<Reference>` ; transfert immédiat (`reversed` → `PayoutReversed`).

{{snippet:stripe_setup}}

{{snippet:stripe_split}}

{{snippet:stripe_payout}}

### 6.4 Adyen

SDK officiel `adyen-go-api-library/v21` (Checkout API v71), module séparé. Flux **Pay by Link** (`POST /paymentLinks`) : page de paiement hébergée par Adyen, comme les autres.

`CheckoutRequest` → Adyen : `Reference` → `reference` ; `Amount` ; `SuccessURL` → `returnUrl` ; `Description`, `CustomerEmail` → `shopperEmail`, `Metadata` ; `Config.LinkTTL` → `expiresAt` (défaut Adyen 24 h, max 70 jours) ; `Config.ManualCapture` → `manualCapture` ; `Splits` → `splits` ; `IdempotencyKey` → en-tête (bornée à 64 caractères). **`CancelURL` est ignoré** (Adyen n'a qu'un `returnUrl`, appelé quel que soit le résultat : lis le statut côté serveur). `RestrictToPhone` ignoré.

Configuration : `Live: true` exige `LiveURLPrefix` (Customer Area → Developers → API URLs). `HMACKey` est la clé du webhook **en hexadécimal**. `WebhookUsername/Password` ajoutent un Basic auth. L'adapter fournit toujours son propre `http.Client` (le SDK modifierait sinon `http.DefaultClient`). `Name` renomme le provider (défaut `adyen`).

**Webhooks** :
- Réponse **`[accepted]` obligatoire** sur chaque notification, y compris celles ignorées, sinon Adyen rejoue puis désactive l'endpoint : `WebhookHandler` le fait via `WebhookResponder`.
- Une requête peut contenir **plusieurs événements** : `ParseWebhookBatch` (`BatchParser`). `ParseWebhook` seul échoue si la requête en contient plusieurs.
- Authenticité : HMAC-SHA256 par notification (`additionalData.hmacSignature`) sur `pspReference:originalReference:merchantAccountCode:merchantReference:montant:devise:eventCode:success`. **Chaque** notification du lot est vérifiée avant tout traitement, y compris celles qu'on ignore.
- Pas de webhook à l'expiration d'un lien : réconcilie avec `GetPayment`.

| Notification Adyen | → `Event.Type` | Notes |
|---|---|---|
| `AUTHORISATION` `success=true`, capture auto | `payment.succeeded` | `ID` = `TransactionID` = PSP reference ; `Reference` = `merchantReference` |
| `AUTHORISATION` `success=true`, `ManualCapture` | `payment.authorized` | fonds **réservés**, rien d'encaissé |
| `AUTHORISATION` `success=false` | `payment.failed` (tentative) | `FailureCode` `refused`, `FailureMessage` = `reason` |
| `CAPTURE` `success=true` (seulement avec `ManualCapture`) | `payment.succeeded` | paiement désigné par `originalReference` |
| `CAPTURE` `success=false`, `CAPTURE_FAILED` | `payment.capture_failed` | peut suivre un `CAPTURE` réussi ; Adyen retente seul les échecs techniques (jusqu'à ~10 jours ouvrés) ; statut inchangé |
| `CANCELLATION` `success=true` | `payment.canceled` | |
| `EXPIRE` | `payment.expired` | la part non capturée de l'autorisation a expiré |
| `REFUND`, `REFUND_FAILED` | `refund.succeeded` / `refund.failed` | `Refund.ID` = PSP reference du remboursement ; `TransactionID` = `originalReference` |
| `CANCEL_OR_REFUND` | `refund.*` si `additionalData["modification.action"]=="refund"`, `payment.canceled` si `"cancel"` | action absente ou inconnue → **ignoré** (rien n'est deviné ; clé non vérifiée sur un compte réel) |
| `NOTIFICATION_OF_CHARGEBACK` | `dispute.opened` | `FundsWithdrawn` faux |
| `CHARGEBACK` | `dispute.opened` | `FundsWithdrawn` = `success` |
| `CHARGEBACK_REVERSED` `success=true` | `dispute.won` | |
| `SECOND_CHARGEBACK` | `dispute.lost` | |
| autres (`REPORT_AVAILABLE`…) | ignoré | |

`Dispute.ID` = PSP reference du paiement d'origine (Adyen n'a pas d'id de litige stable entre ces événements). Un `CAPTURE` en mode capture automatique est ignoré (il doublonnerait `payment.succeeded`).

**Capture manuelle** : `ManualCapture: true` crée les liens avec `manualCapture=true`. Le client paie, les fonds sont **réservés** (`payment.authorized`, statut `authorized`) ; seul le webhook `CAPTURE` (à activer dans Customer Area → Webhooks) donne `payment.succeeded`. `Capture(ctx, CaptureRequest{PaymentID: <PSP reference>, Amount, Reference})` : **`Amount` obligatoire** (Adyen n'accepte pas de capture sans montant ; deviner le total capturerait le mauvais) ; `Reference` = clé d'idempotence ; une capture **partielle annule le reste** de l'autorisation, sauf captures partielles multiples activées sur ton compte. `Void(ctx, pspReference, reference)` annule l'autorisation (Adyen ne l'autorise que pour la capture manuelle ou différée). Les deux sont asynchrones (confirmés par webhook). Pour mélanger automatique et manuel, crée **deux clients** avec des `Name` différents et un endpoint webhook chacun.

**Splits** (Adyen for Platforms) : seller → type `BalanceAccount` avec `account` = balance account id ; plateforme → type `Commission` sans compte ; `Reference` de chaque part répétée. `CanSplit` est vrai dès qu'il y a au moins un vendeur avec un compte. **Non testé contre un compte Adyen for Platforms** : valide les types de split et la prise en charge des frais (`PaymentFee`).

{{snippet:adyen_setup}}

{{snippet:adyen_manual_capture}}

{{snippet:adyen_splits}}

Références complètes des `Config` et des méthodes : annexes A.5 à A.8.

## 7. Marketplace : commissions, répartition, grand livre

Package `github.com/noobmaisfier/pay/marketplace`. **Pur** : aucun appel réseau ni base de données. Tu persistes les `Entry` et les `Plan` avec tes requêtes qlx.

### 7.1 Modèle

- `Seller{ID, Rule, Accounts map[providerName]string, Name}` : `Accounts` donne l'identifiant du bénéficiaire **chez chaque provider** (Stripe `acct_...`, Adyen balance account id, Wave numéro E.164, PayDunya alias de compte).
- `Order{Reference, Lines []Line{SellerID, Amount}}` : une commande peut avoir plusieurs vendeurs, une seule devise.
- `Rule{Rate, Fixed, Min, Max}` : `Rate` en **points de base** (1000 = 10 %), `Fixed` en unités minimales.

### 7.2 Commission

`Rule.Fee(gross) = round_half_up(gross × Rate / 10000) + Fixed`, puis borné par `Min` et `Max` (0 = pas de borne), puis **jamais supérieur au brut**. Calcul en entiers, sans débordement. `marketplace.Split(order, rule)` applique la règle au brut **total** du vendeur dans la commande (le `Fixed` n'est compté qu'une fois par vendeur) et renvoie des `Share{SellerID, Gross, Fee, Net}` triées par identifiant de vendeur, avec `Gross = Fee + Net`.
`marketplace.Allocate(total, weights)` répartit un total au prorata par la méthode du **plus fort reste** : la somme du résultat vaut exactement `total`.

### 7.3 Choisir le mode : `Prepare`

`marketplace.Prepare(order, sellers, collectProvider, Options)` renvoie un `Plan{Mode, Total, Shares, Splits, Transfers}` :
1. **`ModeNative`** si le provider qui encaisse est `NativeSplitter`, que `CanSplit` est vrai pour ces parts et que chaque vendeur a un compte chez lui : `plan.Splits` va dans `CheckoutRequest.Splits` (un split par vendeur au net + une part `platform` = somme des commissions). Les vendeurs dont le net est zéro n'ont pas de split.
2. Sinon **`ModeAfterCharge`** : la plateforme encaisse tout, puis reverse chaque vendeur avec un `Payouter` (`Options.PayoutProvider`, défaut = le provider qui encaisse ; on peut encaisser par carte et payer en mobile money). `plan.Transfers` contient un `PayoutRequest` par vendeur, de référence **déterministe `po:<orderRef>:<sellerID>`**.
3. Sinon **`marketplace.ErrNoSettlement`** : aucun moyen de payer un vendeur (provider sans split ni payout, ou vendeur sans compte chez le provider qui paie). N'encaisse pas : mieux vaut refuser que perdre la part d'un vendeur.
`Options.ForceAfterCharge` ignore le natif. `Options.Description` est la description des reversements (≤ 40 caractères pour Wave).

### 7.4 Exécuter les reversements : `Execute`

`marketplace.Execute(ctx, plan, providers, claim)` parcourt `plan.Transfers`. Pour chacun, il appelle `claim(ctx, reference)` **avant** de payer :
- `(true, nil)` : tu as réservé cette référence (`INSERT ... ON CONFLICT DO NOTHING` a inséré une ligne) → il paie ;
- `(false, nil)` : déjà réservée par un autre passage → `Result.Skipped`.

C'est ta barrière contre le double paiement (indispensable pour PayDunya, qui n'a pas d'idempotence). Une erreur sur un vendeur n'arrête pas les autres ; `Result{Transfer, Payout, Skipped, Err}`. `errors.Is(r.Err, pay.ErrAmbiguous)` = issue inconnue : ne rejoue pas.

### 7.5 Grand livre

`Entry{Key, Account, Kind, Amount (signé), Ref, At}`. `Key` est déterministe : mets-la sous `UNIQUE` ; un webhook rejoué ou un recalcul n'écrit jamais deux fois la même écriture. Comptes : `marketplace.PlatformAccount` (`"platform"`) et `marketplace.SellerAccount(id)` (`"seller:<id>"`). Solde positif = ce que la plateforme doit au vendeur.

| Fonction | Quand | Écritures (compte, signe) | Clé |
|---|---|---|---|
| `SaleEntries(orderRef, shares, at)` | `payment.succeeded` | vendeur `+Net` ; plateforme `+Fee` (si > 0) | `sale:<order>:<seller>`, `fee:<order>:<seller>` |
| `RefundEntries(orderRef, refundID, shares, refund, policy, at)` | `refund.succeeded` | vendeur `−(part − commissionRendue)` ; plateforme `−commissionRendue` | `refund:<refundID>:<seller>`, `refund_fee:<refundID>:<seller>` |
| `DisputeEntries(orderRef, disputeID, shares, amount, providerFee, at)` | `dispute.opened` avec `FundsWithdrawn` | vendeur `−(part du montant + part des frais)` ; la plateforme n'encaisse rien | `dispute:<id>:<seller>` |
| `DisputeWonEntries(...)` (mêmes arguments) | `dispute.won` | vendeur `+` exactement ce qu'avait repris `DisputeEntries` | `dispute_won:<id>:<seller>` |
| `PayoutEntry(payoutRef, sellerID, amount, at)` | reversement créé (réussi OU en cours) | vendeur `−amount` | `payout:<ref>` |
| `PayoutReversedEntry(...)` | reversement échoué/annulé | vendeur `+amount` | `payout_reversed:<ref>` |

Remboursement et litige sont **répartis entre vendeurs au prorata de leur brut** (plus fort reste : somme exacte). Politique de commission au remboursement (`RefundPolicy`) : `FeeRefundedProportionally` (défaut) rend `round(fee × remboursement / brut)` ; `FeeKept` ne rend rien (le vendeur supporte tout) ; `FeeRefunded` rend la commission en premier, jusqu'à concurrence du remboursement. Débit du vendeur = part du remboursement − commission rendue.

Exemple chiffré. Commande : s2 6000 F, s1 3000 F + 1000 F ; règle 10 % + 100 F fixes par vendeur. Parts : s1 brut 4000, commission 500 (400 + 100), net 3500 ; s2 brut 6000, commission 700, net 5300. En natif : splits `s1 3500`, `s2 5300`, `platform 1200`. Remboursement de 2000 F (`FeeRefundedProportionally`) : réparti 800 / 1200 au prorata ; commission rendue 100 / 140 ; écritures `seller:s1 −700`, `seller:s2 −1060`, `platform −100`, `platform −140`, soit exactement 2000 retirés du grand livre.

`marketplace.Balance(entries, currency)` additionne par compte (en SQL : `SUM(amount) ... GROUP BY account`). `marketplace.Available(entries, account, currency, now, hold)` : les **crédits** ne comptent qu'après le délai `hold` (absorbe remboursements et litiges), les **débits** comptent tout de suite ; jamais négatif. `marketplace.ScheduledPayout(sellerID, account, periodKey, available, minimum)` prépare un reversement périodique (`po:<seller>:<periodKey>`, ex. `2026-W50`) si le disponible atteint le minimum : regrouper réduit les frais Wave.

### 7.6 Réconciliation et attente des reversements

Wave n'ayant pas de webhook de reversement, deux outils :
- `marketplace.WaitForPayout(ctx, payouter, id, WaitOptions)` : relit jusqu'à un état terminal, juste après `Payout` quand le statut est `pending` (Wave « processing »). Défauts : pause 1 s ×1,5 jusqu'à 5 s, délai total 30 s. Une panne passagère est tolérée. Délai dépassé → dernier état + `marketplace.ErrStillPending` (pas un échec : confie-le à `ReconcilePayouts`).
- `marketplace.ReconcilePayouts(ctx, providers, records)` : à appeler depuis un cron sur les reversements `reserved`, `pending` ou `ambiguous`. Cherche par id (`GetPayout`) si `ProviderPayoutID` est connu, sinon par `FindPayoutByReference`.

| Verdict | Sens | Action |
|---|---|---|
| `succeeded` | l'argent est parti | marque `succeeded` |
| `failed` | pas parti, ou annulé | marque `failed` ET recrédite le vendeur (`PayoutReversedEntry`) |
| `pending` | toujours en cours | relis plus tard |
| `not_found` | le provider ne connaît pas cette référence | sur Wave/Stripe, rejoue le MÊME `PayoutRequest` sans risque (idempotent) ; sur PayDunya, vérifie à la main |
| `unknown` | relecture impossible (PayDunya sans `GetPayout`, erreur réseau) | `Reconciliation.Err` explique ; vérifie à la main |

`Reconciliation.Duplicate` vrai = **plusieurs** reversements vivants pour la même référence : l'argent a peut-être été versé deux fois, alerte un humain.

Extraits de code des flux marketplace : section 10.

## 8. Abonnements

Package `github.com/noobmaisfier/pay/billing`. **Pur** : aucune horloge cachée (tu passes `now`), pas de base, pas de réseau.

### 8.1 Modèle

Pensé pour Wave, PayDunya et Adyen Pay by Link, qui n'ont **pas de prélèvement automatique** : chaque période est une **facture payée par un lien**, émise quelques jours avant l'échéance et relancée si besoin. Ton app charge la `Subscription`, appelle `Evaluate(now, policy)`, exécute les `Action` renvoyées et sauvegarde le résultat. `Subscription` est une valeur : les fonctions la renvoient modifiée.

- `Plan{ID, Name, Price, Interval (day|week|month|year), Every, TrialDays}`.
- Statuts : `incomplete` (première facture en attente, sans essai), `trialing`, `active`, `past_due`, `expired` (accès coupé), `canceled`.
- **Périodes ancrées** : `PeriodStart(n)` se calcule depuis `Anchor`, jamais de période en période, donc pas de dérive (31 janvier + 1 mois = 28 février, mais + 2 mois = 31 mars ; 29 février + 1 an = 28 février, + 4 ans = 29 février).
- **Référence de facture** : `billing.Reference(subID, epoch, période)` = `sub_<id>_<epoch>_<n>` (alphanumérique + underscores, acceptée par tous les providers). `billing.ParseReference(ref)` la décode (`ok=false` si ce n'est pas un abonnement : c'est ainsi que `OnEvent` distingue commande et abonnement).
- `Epoch` numérote les **phases** du calendrier : +1 à chaque `Reactivate` et à chaque changement de plan qui redémarre le calendrier ; il rend les références uniques même quand les périodes repartent de zéro.
- `PaidThrough()` = fin de la couverture payée (`Carry` tant que la première période d'une nouvelle phase n'est pas payée ; zéro si jamais payé).

### 8.2 `Evaluate` : ce qui se passe à chaque passage

Idempotent : un second appel au même `now` ne renvoie aucune action. Rattrape un cron en panne.

| Situation | Effet | Action |
|---|---|---|
| `canceled` ou `expired` | rien | – |
| changement de plan immédiat impayé depuis plus de `ChangeTTL` | `Pending` abandonné | `ActionChangeExpired` |
| annulation programmée et fin de couverture atteinte | `canceled` | – |
| essai en cours | `trialing` ; la facture de la période 0 est émise à `TrialEnd − InvoiceLead` (une fois) | `ActionIssueInvoice` |
| couverture payée en cours | `active` ; à `PaidThrough − InvoiceLead`, émet la facture suivante (sauf annulation programmée) ; un changement de plan programmé démarre sa nouvelle phase ici | `ActionIssueInvoice` |
| facture nette de crédit à zéro | période réglée sans paiement | `ActionPaidByCredit` |
| paiement dû (échéance passée, ou première facture / fin d'essai impayée) | rattrape la facture si jamais émise ; au-delà de `dû + Grace` (ou `IncompleteTTL` pour la première facture sans essai) → `expired` | `ActionExpire` |
| première facture sans essai, dans le délai | reste `incomplete`, pas de relance | – |
| échéance passée, dans la grâce | `past_due` ; une relance par passage quand un `ReminderOffsets` est atteint | `ActionSendReminder` |

`billing.DefaultPolicy()` : `InvoiceLead` 3 jours, `ReminderOffsets` {0, 48 h, 120 h} (après l'échéance), `Grace` 7 jours, `AccessDuringGrace` vrai, `IncompleteTTL` 48 h, `ChangeTTL` 48 h. Une `Policy` vide équivaut à la politique par défaut. `HasAccess(now, policy)` : faux pour `canceled`/`expired` ; jamais payé → seulement pendant l'essai ; sinon jusqu'à `PaidThrough` (+ `Grace` si `AccessDuringGrace`).

`billing.Charge(ctx, creator, invoice, ChargeOptions)` crée le lien de paiement d'une facture (`Reference` = celle de la facture, `IdempotencyKey` = idem, `Metadata["subscription_id"]`). `creator` est un `*pay.Router` ou un `pay.Provider`.

### 8.3 `ApplyPayment`

`sub.ApplyPayment(ref, paid Money) (Subscription, applied bool, error)` : à appeler à `payment.succeeded` quand `ParseReference(ref)` est ok. `paid` doit égaler le **montant de la facture** (prix net du crédit déduit, ou montant du changement de plan) : lis `e.Payment.Amount`, ce que le provider a réellement encaissé.

| Cas | Résultat |
|---|---|
| référence d'un autre abonnement, ou pas une référence d'abonnement | `ErrWrongSubscription` |
| facture d'un changement immédiat en attente, montant exact | bascule de phase, `applied=true` |
| … montant différent | `ErrAmountMismatch` |
| ancienne phase, ou période déjà payée (webhook rejoué) | `(s, false, nil)` : sans effet |
| `epoch+1` période 0 sans changement en attente (abandonné/expiré/annulé) | **`ErrNoPendingChange`** : argent encaissé, rembourse ou refais le changement |
| autre `epoch` futur | `ErrWrongSubscription` |
| abonnement `expired` ou `canceled` | **`ErrExpired`** : argent encaissé, rembourse ou `ApplyLatePayment` |
| période sautée | `ErrOutOfOrder` |
| montant ≠ facture | `ErrAmountMismatch` |
| sinon | période payée, crédit consommé, `active`, `applied=true` |

`sub.ApplyLatePayment(now, paid)` réactive un abonnement expiré/annulé à partir d'un paiement reçu après coup : le calendrier repart de `now` avec une nouvelle `Epoch`, première période payée. `sub.Reactivate(now)` repart sans paiement (statut `incomplete`, nouvelles références). `sub.Cancel(now, atPeriodEnd)` : en fin de période (plus aucune facture, accès conservé jusqu'au bout) ou immédiat (aucun remboursement calculé : fais-le avec `pay.Refunder`).

### 8.4 Changer de plan : `ChangePlan`

`sub.ChangePlan(now, newPlan, ChangeOptions{Timing, NoProration}) (Subscription, *Invoice, error)`.

- **Pendant l'essai** : le plan est simplement remplacé (aucun prorata, aucune facture).
- **`TimingAuto`** (défaut) : immédiat si le nouveau plan coûte plus cher **par jour** (comparaison par produit en croix, mois = 30 jours, année = 365, uniquement pour comparer), sinon en fin de période. `TimingImmediate` et `TimingAtPeriodEnd` forcent le choix.
- **Fin de période** (downgrade) : aucun prorata, aucun remboursement ; renvoie `(s, nil, nil)` ; le plan change tout seul dans `Evaluate`, juste avant la facture suivante, **sans coupure d'accès** (`Carry`).
- **Immédiat** : le temps **non utilisé** de l'ancien plan devient un crédit `prix × restant/total` (entiers, arrondi au plus proche). Le reste dû = nouveau prix − (crédit + solde existant). Chaque changement immédiat **démarre une nouvelle phase** ancrée à l'instant du changement (`Epoch+1`), ce qui gère aussi les changements d'intervalle (mensuel → annuel). Si le reste dû est positif, renvoie une `*Invoice` de référence `sub_<id>_<epoch+1>_0` ; **l'abonné reste sur son ancien plan jusqu'au paiement** (sans carte enregistrée, on ne monte pas un client en gamme avant qu'il ait payé) ; `ApplyPayment` bascule. Si le crédit couvre tout, le changement est appliqué tout de suite sans paiement, et le surplus reste en **solde de crédit** (`Subscription.Credit`), déduit des factures suivantes (`ActionPaidByCredit` quand une facture tombe à zéro).
- `NoProration` : pas de crédit pour le temps non utilisé (le client paie le prix entier ; rarement souhaitable).
- Refus : `ErrSamePlan`, `ErrCurrencyChange`, `ErrChangePending` (un changement immédiat attend déjà son paiement), `ErrInvoiceOutstanding` (une facture est en attente), `ErrNotChangeable` (annulation programmée, statut ni essai ni actif, jamais payé, couverture terminée).
- `sub.CancelPendingChange()` abandonne un changement en attente (expire aussi son lien de paiement avec `pay.Expirer`).
- Pas de remboursement automatique d'un crédit résiduel : si tu préfères rembourser plutôt que garder un solde, fais-le avec `pay.Refunder`.

Exemple chiffré : Pro 15 000 F/mois payé le 1er janvier (période 1er janvier → 1er février, 31 jours). Le 11 janvier : Business 30 000 F. Crédit = 15 000 × 21/31 = 10 161 F ; reste dû **19 839 F** ; facture `sub_<id>_1_0` du 11 janvier au 11 février ; après paiement : phase 1, ancre le 11 janvier, renouvellements les 11 février, 11 mars. Variante : passage immédiat à Basic 5 000 F : le crédit 10 161 F couvre tout, appliqué sans paiement, solde 5 161 F ; la facture suivante (3 jours avant le 11 février) tombe à zéro (payée par crédit, solde 161 F) ; la suivante est de 4 839 F.

Extraits de code des flux d'abonnement : section 10.

## 9. API HTTP et client TypeScript

### 9.1 `payhttp` (côté Go)

Deux handlers `net/http` à monter (le mux doit déclarer `{provider}` et `{id}` pour le second) :

- `payhttp.CheckoutHandler(creator, resolve, ...Options)` : `POST` → **201** + `pay.Checkout` en JSON. `resolve(ctx, r, body)` transforme l'**intention** du client en `pay.CheckoutRequest` : c'est là que tu authentifies, relis la commande, vérifies le propriétaire et fixes le montant.
- `payhttp.PaymentHandler(lookup, authorize, ...Options)` : `GET /payments/{provider}/{id}` → **200** + `pay.Payment`. `authorize` est **obligatoire** (le constructeur panique sans lui : sans autorisation, n'importe qui lirait n'importe quel paiement) et s'exécute **avant** tout appel au provider.
- `*payhttp.Error{Status, Code, Message}` : l'erreur que ton code renvoie volontairement (401, 403, 404, 409, 422...). Toute autre erreur est traduite sans fuite d'informations internes.

| Cas | Statut | `error.code` |
|---|---|---|
| `*payhttp.Error` | son `Status` | son `Code` |
| méthode incorrecte | 405 | `method_not_allowed` |
| corps trop gros (défaut 64 Kio) | 413 | `body_too_large` |
| corps non JSON | 400 | `invalid_json` |
| `provider`/`id` manquants | 400 | `invalid_path` |
| provider ou paiement inconnu | 404 | `not_found` |
| `ErrNoProvider`, `ErrUnsupported` | 422 | `unsupported` |
| `*pay.Error` retryable | 503 | `provider_unavailable` |
| `*pay.Error` non retryable | 422 | `provider_error` |
| autre erreur | 500 | `internal` |

Les messages des providers ne sortent jamais vers le client (ils sont loggés). Réponses : `Content-Type: application/json`, `Cache-Control: no-store`. Corps d'erreur : `{"error":{"code":"...","message":"..."}}`. Contrat JSON exact : annexe C (fixtures partagées par les tests Go et TypeScript).

### 9.2 Client TypeScript (`@noobmaisfier/pay-client`)

Zéro dépendance, React optionnel (`@noobmaisfier/pay-client/react`). Il n'a **aucune clé API** : il appelle ton backend.

- `createPayClient({baseUrl, fetch?, headers?, credentials?, timeoutMs?})` renvoie `{createCheckout, getPayment, waitForPayment, redirectToCheckout}`. `baseUrl` = là où tu as monté les handlers (ex. `/api/pay`) ; les chemins sont `/checkouts` et `/payments/{provider}/{id}`. `headers` peut être une fonction asynchrone (jeton rafraîchi). Délai par requête : 15 s par défaut.
- `createCheckout(body, {signal?, idempotencyKey?})` : `body` est une **intention opaque** (`{orderId}`), jamais un prix.
- `waitForPayment(provider, id, opts)` : relit jusqu'à ce que le statut ne soit plus `pending` (donc **aussi à `authorized`** : le client a payé, la capture se fera plus tard). Pour attendre l'encaissement : `until: (p) => isFinal(p.status)`. Backoff 2 s → ×1,5 → 8 s ; délai total 5 min ; tolère jusqu'à 5 erreurs retryables consécutives (réseau, 503) ; `PayTimeoutError` (avec `lastPayment`) au délai ; `AbortSignal` supporté. Le polling est une commodité d'affichage : seul le webhook livre la commande.
- `redirectToCheckout(checkout, navigate?)` : refuse tout ce qui n'est pas `https:` (ou `http:` sur `localhost`).
- Réponses **validées à l'exécution** (`parseCheckout`, `parsePayment`) : un backend mal configuré donne `invalid_response`, pas un `undefined` plus loin.
- `PayError{status, code, retryable}` : `retryable` vrai pour `status` 0 (réseau/timeout), 429, 503. Codes générés côté client : `network_error`, `request_timeout`, `invalid_response`, `http_<statut>`, `timeout` (`PayTimeoutError`, non retryable). Une annulation voulue (`AbortSignal`) est relancée **telle quelle**, pas déguisée en `PayError`.
- `PaymentStatus` : `pending`, `authorized`, `succeeded`, `failed`, `expired`, `canceled`, `refunded`. `isFinal(status)` est faux pour `pending` et `authorized` ; `isSettled(status)` est vrai pour tout sauf `pending`.
- Hooks React : `usePayment(client, provider?, id?, options)` (suit le paiement, se désabonne au démontage, ne lit rien sans id ou si `enabled=false`) et `useCheckout(client)` (`start`, `startAndRedirect`, ne lève pas, ne met jamais d'état à jour après démontage).
- Utilitaires : `formatMoney(money, locale?)`, `toMajor(money)`, `exponent(currency)` (mêmes règles de décimales que le Go).

Exemples : section 10.8. API complète : annexe B.

## 10. Workflows complets

Tous les extraits Go et TypeScript de cette section et des sections 6 et 9 sont **compilés** (`go vet`, `tsc`) : ils ne dérivent pas du code. Les fonctions `loadOrder`, `insertPaymentEvent`, `savePlan`, etc. représentent **tes** requêtes qlx et ton code métier ; elles sont vides dans le fichier source `examples/workflows/workflows.go`.

### 10.1 Paiement simple (commande → paiement → livraison)

1. Le front appelle `pay.createCheckout({orderId})` : jamais de prix.
2. `ResolveCheckout` authentifie l'utilisateur, relit la commande (propriétaire vérifié) et fixe le montant ; `router.CreateCheckout` renvoie l'URL du provider.
3. Le front appelle `redirectToCheckout`.
4. Le provider appelle `POST /webhooks/{provider}` : `WebhookHandler` vérifie la signature, `OnEvent` insère l'événement (clé unique), marque la commande payée via `Payment.Reference`, stocke `Payment.TransactionID`.
5. Au retour, le front peut suivre le statut avec `waitForPayment` (affichage seulement).

{{snippet:setup}}

{{snippet:resolve_checkout}}

{{snippet:on_event}}

### 10.2 Marketplace : encaisser et répartir

1. `Prepare` choisit le mode (natif si possible, sinon après encaissement) et refuse si un vendeur ne peut pas être payé.
2. Tu sauvegardes le `Plan`, puis `router.CreateCheckout` avec `Splits: plan.Splits` (vide en mode après-encaissement).
3. À `payment.succeeded` : `SaleEntries` crédite chaque vendeur et ta commission ; en mode après-encaissement, `Execute` reverse chaque vendeur avec le `claim` qui évite le double paiement.

{{snippet:marketplace_checkout}}

{{snippet:settle_sellers}}

### 10.3 Remboursement et litige

1. Tu lances `Refund` (Wave : id du checkout ; Stripe : id de session ; Adyen : PSP reference).
2. Le webhook `refund.succeeded` arrive : tu retrouves la commande par `Payment.TransactionID` et `RefundEntries` répartit le remboursement entre vendeurs (commission rendue au prorata par défaut).
3. `dispute.opened` avec `FundsWithdrawn` : `DisputeEntries` reprend le montant au vendeur. `dispute.won` : `DisputeWonEntries` restitue exactement ce qui avait été repris. Utilise `Dispute.RespondBy` pour ne pas rater la date limite de contestation.

{{snippet:refund_dispute}}

### 10.4 Reversements Wave : réconciliation et versement hebdomadaire

Wave n'a pas de webhook de reversement : un cron relit les reversements en suspens ; un versement hebdomadaire regroupe le solde disponible (moins de frais).

{{snippet:reconcile_cron}}

{{snippet:weekly_payout}}

### 10.5 Abonnement par lien

1. `billing.New` crée l'abonnement ; tu le sauvegardes.
2. Un cron horaire appelle `Evaluate(now)` ; tu sauvegardes l'état puis exécutes les actions : `ActionIssueInvoice` et `ActionSendReminder` → `billing.Charge` crée le lien que tu envoies au client ; `ActionPaidByCredit` → rien à encaisser ; `ActionExpire` → coupe l'accès ; `ActionChangeExpired` → expire le lien du changement abandonné.
3. À `payment.succeeded` dont la référence est `sub_...`, `ApplyPayment` prolonge la période (idempotent).
4. Sans paiement : relances à 0, 2 et 5 jours après l'échéance, `past_due` avec accès conservé, puis `expired` après 7 jours.
5. Paiement après expiration : `ErrExpired` → rembourse ou `ApplyLatePayment`.

{{snippet:billing_cron}}

{{snippet:apply_subscription_payment}}

### 10.6 Changement de plan

Upgrade (immédiat, prorata) : facture du reste à payer, plan inchangé jusqu'au paiement. Downgrade : programmé en fin de période, sans coupure d'accès. Le lien n'est renvoyé que s'il y a un reste à payer.

{{snippet:change_plan}}

### 10.7 Capture manuelle (Adyen)

1. Crée le client avec `ManualCapture: true` (extrait `adyen_manual_capture` en section 6.4) et route les paiements concernés vers lui.
2. `payment.authorized` : fonds réservés. Stocke `Payment.TransactionID` (PSP reference), ne livre rien.
3. Tu vérifies stock/fraude, puis `Capture(PSP reference, montant, référence)` ou `Void`.
4. Le webhook `CAPTURE` donne `payment.succeeded` (livre alors) ; `CANCELLATION` donne `payment.canceled` ; `EXPIRE` donne `payment.expired`.
5. `payment.capture_failed` peut arriver même après une capture réussie : alerte-toi et ne livre pas.

### 10.8 Client TypeScript

{{snippet:ts_checkout}}

{{snippet:ts_react}}

### 10.9 Tâches planifiées à prévoir

| Tâche | Fréquence | Appelle |
|---|---|---|
| Faire avancer les abonnements | toutes les heures | `Subscription.Evaluate` sur les abonnements `NOT IN ('canceled','expired')` |
| Réconcilier les reversements | toutes les quelques minutes | `marketplace.ReconcilePayouts` sur `reserved`/`pending`/`ambiguous` |
| Réconcilier les paiements `pending` | toutes les quelques minutes | `GetPayment` (Wave et les liens Adyen n'envoient rien à l'expiration) |
| Versement vendeur groupé | hebdomadaire | `marketplace.Available` + `ScheduledPayout` + `Payout` |
| Alertes | continu | `payment.capture_failed`, `Reconciliation.Duplicate`, reversements `ambiguous`, litiges avec `RespondBy` proche |

## 11. Schéma SQL

Trois migrations à copier dans tes migrations qlx (adapte le nom de la colonne propriétaire : `tenant_id`, `org_id`, `shop_id`…). Aucune n'est exécutée par la lib.

**Identifiants : UUID v7.** Ils sont triés par date de création (48 bits de millisecondes + aléa) : les insertions tombent en fin d'index au lieu de se disperser (moins de fragmentation), et `ORDER BY id` suit l'ordre de création. Ils sont aussi uniques entre tenants, ce dont dépendent les clés d'idempotence (règle 12, section 2). Contrepartie : l'id révèle la date de création à la milliseconde (ce n'est pas un secret, et `payhttp` exige de toute façon un `authorize`) et il a moins d'aléa qu'un UUID v4 (74 bits au lieu de 122).
- **PostgreSQL 18+** : `uuidv7()` est natif, `000_uuidv7.sql` ne fait rien.
- **PostgreSQL ≤ 17** : `000_uuidv7.sql` crée une fonction `uuidv7()` équivalente (trié à la milliseconde, ordre non garanti au sein d'une même milliseconde).
- **Côté Go**, génère les ids dont tu as besoin AVANT l'insertion (l'id d'un abonnement entre dans les références de facture) avec `uuid.NewV7` (stdlib depuis Go 1.27, ou `github.com/google/uuid` ≥ 1.6). qlx valide le format `uuid7`.
- Si tes ids ne sont pas des UUID, remplace le type `uuid` des colonnes d'identifiant, mais garde l'unicité entre tenants.

### 11.1 `migrations/000_uuidv7.sql`

{{file:migrations/000_uuidv7.sql|sql}}

### 11.2 `migrations/001_payments.sql`

{{file:migrations/001_payments.sql|sql}}

### 11.3 `migrations/002_marketplace_billing.sql`

{{file:migrations/002_marketplace_billing.sql|sql}}

## 12. Sécurité : liste de contrôle

1. Le montant, la devise et les parts viennent **toujours** du serveur ; le navigateur n'envoie qu'une intention.
2. `PaymentHandler` a un `authorize` qui vérifie la propriété du paiement (IDOR).
3. Les webhooks sont lus en **corps brut** et vérifiés avant tout traitement ; la taille est bornée (`MaxBody`).
4. Les événements sont dédupliqués par `Event.ID` (`UNIQUE (provider, event_id)`).
5. Les secrets (clés API, `WebhookSecret`, `HMACKey`) restent côté serveur ; le client TypeScript n'en a aucun.
6. PayDunya : laisse la re-vérification `confirm` activée (le hash d'IPN est statique).
7. Wave : active le request signing (`SigningSecret`) ; une clé API fuitée ne suffit plus à appeler l'API.
8. Adyen : vérifie la clé HMAC par endpoint (automatique ≠ manuel) ; ajoute un Basic auth si possible.
9. Reversements : `claim` en base avant d'appeler le provider ; `ErrAmbiguous` ne se rejoue jamais ; surveille `Reconciliation.Duplicate`.
10. Les messages d'erreur des providers ne sortent jamais vers le navigateur (déjà fait par `payhttp`).
11. `redirectToCheckout` n'accepte que `https` (ou `http` sur localhost).
12. Les liens de paiement envoyés par email/SMS sont des secrets au porteur : expire-les (`pay.Expirer`) quand une facture est abandonnée.

## 13. Dépannage

| Symptôme | Cause probable | Correction |
|---|---|---|
| Webhook Wave en 401 | corps modifié par un middleware (JSON re-sérialisé), mauvais `WebhookSecret`, horloge décalée de plus de 5 min, ou mode signing/secret partagé confondus | passe le corps brut, vérifie le secret et l'horloge |
| Adyen rejoue ou désactive le webhook | réponse sans `[accepted]` ; `HMACKey` non hexadécimale ; réponse non 200 | utilise `WebhookHandler` (il répond `[accepted]`) ; clé hex |
| Adyen 401 sur le webhook | `HMACKey` d'un autre endpoint (automatique vs manuel) ; Basic auth différent | une clé par endpoint |
| `ErrUnsupported` à `CreateCheckout` avec `Splits` | provider non `NativeSplitter`, ou `CanSplit` faux (Stripe avec plusieurs vendeurs) | passe par `marketplace.Prepare` (il choisit le mode après-encaissement) |
| `marketplace.ErrNoSettlement` | provider sans split ni payout, ou vendeur sans compte chez le provider qui paie | ajoute le compte du vendeur (`Seller.Accounts`) ou un `PayoutProvider` |
| Reversement PayDunya en `ErrAmbiguous` | timeout ou 5xx : on ne sait pas si l'argent est parti | ne rejoue pas ; vérifie le tableau de bord ; marque `succeeded` ou `failed` |
| IPN PayDunya en 503 | `confirm` injoignable ; PayDunya ne documente pas de retry | réconcilie avec `GetPayment` |
| Paiement `pending` à jamais | Wave et les liens Adyen n'envoient pas de webhook à l'expiration | job de réconciliation (`GetPayment`) |
| `payment.failed` puis paiement réussi plus tard | normal : `failed` est une tentative | n'en fais pas un échec définitif |
| `billing.ErrAmountMismatch` | un crédit est déduit, ou montant encaissé ≠ facture | compare à `sub.InvoiceFor(n).Amount` ; passe `e.Payment.Amount` (le réel) |
| `billing.ErrExpired` | paiement reçu après expiration ou annulation | rembourse ou `ApplyLatePayment` |
| `billing.ErrNoPendingChange` | paiement d'un changement de plan abandonné/expiré | rembourse ou refais `ChangePlan` |
| `Capture` Adyen refusé | montant supérieur à l'autorisé, autorisation expirée, ou `PaymentID` = id du lien au lieu de la PSP reference | utilise `Payment.TransactionID` de `payment.authorized` |
| `refund.succeeded` sans commande retrouvée | `TransactionID` non stocké à `payment.succeeded` | stocke-le (Adyen : PSP reference ; Stripe : PaymentIntent) |
| Événements en double en base | pas de contrainte `UNIQUE (provider, event_id)` | ajoute-la |
| Une vente ou un reversement manque pour un tenant alors que le paiement existe | collision de clés entre tenants (ids non globaux, ex. commande `1001` chez deux tenants), masquée par `ON CONFLICT DO NOTHING` | identifiants UUID v7, ou préfixe les références par le tenant |
| Wave : « success URL must use https » | URL de retour non https | utilise https |
| TypeScript `invalid_response` | le backend a renvoyé autre chose que le contrat (page HTML d'un proxy, statut inconnu) | vérifie la route et le contrat (annexe C) |
| `waitForPayment` rend `authorized` alors que tu attendais `succeeded` | l'arrêt par défaut est « le client a fini » | passe `until: (p) => isFinal(p.status)` |
| `go build` échoue dans `providers/stripe` ou `providers/adyen` | version du cœur non résolue | vérifie que le tag `v0.1.0` (ou la version requise) existe sur GitHub ; `go mod tidy` |

## 14. Limites et points non vérifiés

- **Aucun adapter n'a été exécuté contre l'API réelle de son provider** (pas de clés lors du développement). Les tests utilisent les docs, les SDK officiels et des serveurs HTTP factices.
- **Adyen for Platforms** : les types de split `BalanceAccount` et `Commission`, et la prise en charge des frais (`PaymentFee`), ne sont pas validés sur un compte réel.
- **Adyen `CANCEL_OR_REFUND`** : la clé `additionalData["modification.action"]` n'est pas vérifiée sur un compte réel (absente → événement ignoré). `EXPIRE` et `CAPTURE_FAILED` suivent la doc Adyen consultée.
- **Adyen** : support du XOF et des moyens de paiement locaux à vérifier sur ton compte.
- **Wave** : le statut de reversement `reversed` n'est pas documenté (traduit par prudence) ; aucun webhook de reversement n'existe.
- **Stripe Connect** : disponibilité à vérifier dans le pays de tes vendeurs.
- Non implémenté : abonnements natifs avec tokenisation (Stripe/Adyen), capture manuelle Stripe, remboursement automatique d'un crédit résiduel, Orange Money, CinetPay, annulation de reversement Wave (`/reverse`), remboursement PayDunya (pas d'API documentée).
- Les `go.sum` de `providers/stripe` et `providers/adyen` sont incomplets : lance `go mod tidy`.
- **Migrations SQL** : exécutées sur PostgreSQL 16 (contraintes, requêtes d'idempotence, solde, `uuidv7()` de repli). Le `uuidv7()` natif de PostgreSQL 18 et la génération `qlx gen` ne sont pas testés.
- **Multi-tenant** : seule la table `payments` porte la colonne propriétaire (`tenant_id`, nullable). Les autres tables ne l'ont pas encore : décide du nom (tenant ou org) puis ajoute-la partout, avec une clé étrangère et des index adaptés.

## 15. Annexes : références générées depuis le code

### A. API Go (`go doc -all`)

#### A.1 Cœur : `github.com/noobmaisfier/pay`

{{godoc:core}}

#### A.2 `billing`

{{godoc:billing}}

#### A.3 `marketplace`

{{godoc:marketplace}}

#### A.4 `payhttp`

{{godoc:payhttp}}

#### A.5 `providers/wave`

{{godoc:wave}}

#### A.6 `providers/paydunya`

{{godoc:paydunya}}

#### A.7 `providers/stripe`

{{godoc:stripe}}

#### A.8 `providers/adyen`

{{godoc:adyen}}

### B. API TypeScript (fichiers `.d.ts` générés par `tsc`)

#### B.1 `types`

{{dts:types}}

#### B.2 `errors`

{{dts:errors}}

#### B.3 `client`

{{dts:client}}

#### B.4 `guards`

{{dts:guards}}

#### B.5 `money`

{{dts:money}}

#### B.6 `react`

{{dts:react}}

#### B.7 `index` (exports publics)

{{dts:index}}

### C. Contrat JSON partagé (fixtures vérifiées par les tests Go et TypeScript)

`POST /checkouts` → 201 :

{{file:contract/checkout.json|json}}

`GET /payments/{provider}/{id}` → 200, paiement encaissé :

{{file:contract/payment.json|json}}

… paiement en attente (les champs vides sont **absents**) :

{{file:contract/payment_pending.json|json}}

… capture manuelle, fonds réservés :

{{file:contract/payment_authorized.json|json}}

Erreur (toute réponse non 2xx) :

{{file:contract/error.json|json}}

### D. Exemples exécutables complets

Paiement simple (stdlib, stockage en mémoire) :

{{file:examples/shop/main.go|go}}

Marketplace (encaissement Wave, reversements après encaissement, grand livre, remboursements, litiges) :

{{file:examples/marketplace/main.go|go}}

## 16. Glossaire

- **Checkout** : page de paiement hébergée par le provider ; on y redirige le client.
- **Reference** : ton identifiant (commande, facture, `sub_...`), qui revient dans `Payment.Reference`.
- **TransactionID** : identifiant de transaction côté provider qui relie remboursements et litiges au paiement d'origine (PSP reference Adyen, PaymentIntent Stripe).
- **PSP reference** : identifiant Adyen d'un paiement ou d'une modification.
- **Autorisation / capture** : en capture manuelle, l'autorisation réserve les fonds du client ; la capture les encaisse. Une capture partielle peut annuler le reste.
- **Split natif** : répartition du paiement entre vendeurs et plateforme faite par le provider pendant l'encaissement (Stripe Connect, Adyen for Platforms).
- **Reversement après encaissement** : la plateforme encaisse tout puis paie les vendeurs (Wave Payout, PayDunya PER, transferts Stripe).
- **PER** : « Paiement Et Redistribution » de PayDunya, transferts gratuits vers d'autres comptes PayDunya.
- **IPN** : notification de paiement de PayDunya (webhook sans signature réelle).
- **Claim** : réservation d'une référence de reversement en base avant de payer ; barrière contre le double paiement.
- **Grand livre** : suite d'écritures signées (`Entry`) à clés déterministes ; les soldes sont des sommes.
- **Phase / Epoch** : segment du calendrier d'un abonnement ; change à la réactivation et à chaque changement de plan qui redémarre le calendrier.
- **Carry** : couverture reportée d'une phase à la suivante pour qu'un changement programmé ne coupe pas l'accès.
- **Crédit** : solde déduit des prochaines factures (temps non utilisé d'un ancien plan).
- **Relance (dunning)** : rappel envoyé après une échéance impayée.
- **Verdict** : conclusion de `ReconcilePayouts` sur un reversement.
- **Idempotence** : rejouer une opération n'a pas d'effet supplémentaire.
- **UUID v7** : identifiant de 128 bits dont les 48 premiers bits sont la date en millisecondes ; trié par création, unique entre tenants.
