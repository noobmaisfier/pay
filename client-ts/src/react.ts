/**
 * Hooks React (optionnels) : `import { usePayment, useCheckout } from "@noobmaisfier/pay-client/react"`.
 * Nécessite React ≥ 18 ; le reste de la lib n'en dépend pas.
 */
import { useCallback, useEffect, useRef, useState } from "react";
import type { PayClient, RequestOptions, WaitOptions } from "./client.js";
import type { Checkout, Payment } from "./types.js";

export interface UsePaymentOptions extends Omit<WaitOptions, "signal" | "onUpdate"> {
  /** false : ne rien lire (ex. tant que l'utilisateur n'est pas revenu de la page de paiement). */
  enabled?: boolean;
}

export interface UsePaymentResult {
  payment: Payment | undefined;
  error: Error | undefined;
  /** Vrai tant que le paiement est `pending` et que la lecture continue. */
  loading: boolean;
}

/**
 * Suit un paiement jusqu'à un état terminal (polling avec backoff) et se
 * désabonne au démontage. Sans `provider` ou `id`, ne fait rien.
 */
export function usePayment(client: PayClient, provider?: string, id?: string, options: UsePaymentOptions = {}): UsePaymentResult {
  const [payment, setPayment] = useState<Payment>();
  const [error, setError] = useState<Error>();
  const [loading, setLoading] = useState(false);
  const opts = useRef(options);
  opts.current = options;

  useEffect(() => {
    if (!provider || !id || opts.current.enabled === false) return;
    const ac = new AbortController();
    setLoading(true);
    setError(undefined);
    client
      .waitForPayment(provider, id, { ...opts.current, signal: ac.signal, onUpdate: (p) => !ac.signal.aborted && setPayment(p) })
      .catch((e: unknown) => {
        if (!ac.signal.aborted) setError(e instanceof Error ? e : new Error(String(e)));
      })
      .finally(() => {
        if (!ac.signal.aborted) setLoading(false);
      });
    return () => ac.abort();
  }, [client, provider, id]);

  return { payment, error, loading };
}

export interface UseCheckoutResult {
  checkout: Checkout | undefined;
  error: Error | undefined;
  loading: boolean;
  /** Crée le checkout. Renvoie undefined en cas d'erreur (lis `error`). */
  start: (body?: object, opts?: RequestOptions) => Promise<Checkout | undefined>;
  /** Crée le checkout puis redirige le navigateur vers la page de paiement. */
  startAndRedirect: (body?: object, opts?: RequestOptions) => Promise<void>;
}

/** Crée un checkout depuis un composant ; n'écrit jamais d'état après le démontage. */
export function useCheckout(client: PayClient): UseCheckoutResult {
  const [state, setState] = useState<{ checkout?: Checkout; error?: Error; loading: boolean }>({ loading: false });
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  const start = useCallback(
    async (body?: object, opts?: RequestOptions) => {
      setState({ loading: true });
      try {
        const checkout = await client.createCheckout(body, opts);
        if (alive.current) setState({ checkout, loading: false });
        return checkout;
      } catch (e) {
        if (alive.current) setState({ error: e instanceof Error ? e : new Error(String(e)), loading: false });
        return undefined;
      }
    },
    [client],
  );

  const startAndRedirect = useCallback(
    async (body?: object, opts?: RequestOptions) => {
      const checkout = await start(body, opts);
      if (checkout) client.redirectToCheckout(checkout);
    },
    [client, start],
  );

  return { checkout: state.checkout, error: state.error, loading: state.loading, start, startAndRedirect };
}
