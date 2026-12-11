import * as React from "react";
import { createPayClient } from "../src/index.js";
import { useCheckout, usePayment } from "../src/react.js";

// BEGIN ts_react
const pay = createPayClient({ baseUrl: "/api/pay", credentials: "include" });

export function PayButton({ orderId }: { orderId: string }) {
  const { startAndRedirect, loading, error } = useCheckout(pay);
  return (
    <>
      <button disabled={loading} onClick={() => startAndRedirect({ orderId })}>
        {loading ? "Redirection…" : "Payer"}
      </button>
      {error && <p role="alert">Paiement impossible : {error.message}</p>}
    </>
  );
}

/** Page de retour : suit le paiement jusqu'à un état terminal et se désabonne au démontage. */
export function PaymentStatus({ provider, id }: { provider: string; id: string }) {
  const { payment, error, loading } = usePayment(pay, provider, id, { timeoutMs: 120_000 });
  if (error) return <p role="alert">Impossible de lire le paiement ({error.message})</p>;
  if (loading || !payment) return <p>Vérification du paiement…</p>;
  return <p>{payment.status === "succeeded" ? "Merci, paiement reçu" : `Statut : ${payment.status}`}</p>;
}
// END ts_react
