import { createPayClient, formatMoney, isFinal, PayError, PayTimeoutError } from "../src/index.js";

// BEGIN ts_checkout
const pay = createPayClient({
  baseUrl: "/api/pay", // là où tu as monté CheckoutHandler et PaymentHandler
  credentials: "include", // cookies de session
});

/** Clic sur « Payer » : envoie une INTENTION (orderId), jamais un prix. */
export async function startPayment(orderId: string): Promise<void> {
  try {
    const checkout = await pay.createCheckout({ orderId }, { idempotencyKey: `checkout:${orderId}` });
    sessionStorage.setItem("checkout", JSON.stringify({ provider: checkout.provider, id: checkout.id }));
    pay.redirectToCheckout(checkout); // refuse tout ce qui n'est pas https
  } catch (e) {
    if (e instanceof PayError) {
      if (e.code === "order_already_paid") return; // un de TES codes (payhttp.Error)
      if (e.code === "unsupported") throw new Error("Aucun moyen de paiement disponible pour cette commande");
      if (e.retryable) throw new Error("Service de paiement momentanément indisponible, réessayez");
    }
    throw e;
  }
}

/** Au retour du provider : le polling n'est qu'un confort d'affichage, seul le webhook livre la commande. */
export async function afterReturn(): Promise<string> {
  const { provider, id } = JSON.parse(sessionStorage.getItem("checkout") ?? "{}") as { provider: string; id: string };
  try {
    const p = await pay.waitForPayment(provider, id, { timeoutMs: 120_000 });
    switch (p.status) {
      case "succeeded":
        return `Payé : ${p.amount ? formatMoney(p.amount, "fr-FR") : ""}`;
      case "authorized":
        return "Paiement accepté, en cours de validation"; // capture manuelle : pas encore encaissé
      default:
        return "Paiement non abouti";
    }
  } catch (e) {
    if (e instanceof PayTimeoutError) return "Toujours en cours, nous vous préviendrons par email";
    throw e;
  }
}

/** Attendre l'ENCAISSEMENT d'une capture manuelle (peut prendre des jours : à éviter côté UI). */
export const untilCaptured = (provider: string, id: string) =>
  pay.waitForPayment(provider, id, { until: (p) => isFinal(p.status), timeoutMs: 600_000 });
// END ts_checkout
