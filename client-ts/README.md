# @noobmaisfier/pay-client

Client TypeScript léger pour la lib Go `pay` : crée un checkout et suit un paiement. Zéro dépendance ; React optionnel.

```ts
import { createPayClient, PayError, formatMoney } from "@noobmaisfier/pay-client";

const pay = createPayClient({ baseUrl: "/api/pay", credentials: "include" });

try {
  const checkout = await pay.createCheckout({ orderId });   // intention, jamais un prix
  pay.redirectToCheckout(checkout);                          // https uniquement
} catch (e) {
  if (e instanceof PayError && e.code === "order_already_paid") { /* ... */ }
}

const payment = await pay.waitForPayment("wave", checkoutId, { timeoutMs: 120_000 });
```

- `PayError` : `status`, `code` stable, `retryable`. Codes du backend : `invalid_json`, `unsupported`, `not_found`, `provider_unavailable`, `provider_error`, `internal`, plus les tiens. Générés ici : `network_error`, `request_timeout`, `invalid_response`, `http_<statut>`.
- `waitForPayment` : s'arrête dès que le client a fini (tout statut ≠ `pending`, donc aussi `authorized`) ; passe `until: (p) => isFinal(p.status)` pour attendre l'encaissement d'une capture manuelle. Backoff 2 s → 8 s, tolère 5 pannes passagères consécutives, `PayTimeoutError` (avec le dernier état) au délai, `AbortSignal` supporté.
- Les réponses sont **validées à l'exécution** (`parseCheckout`, `parsePayment`) : un backend mal configuré donne `invalid_response`, pas un `undefined` plus loin.
- React : `import { usePayment, useCheckout } from "@noobmaisfier/pay-client/react"`.

```bash
npm install && npm test   # 23 tests ; lit les fixtures ../contract partagées avec les tests Go
```
