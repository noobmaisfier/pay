import { PayError, PayTimeoutError } from "./errors.js";
import { parseCheckout, parsePayment } from "./guards.js";
import { isSettled, type Checkout, type Payment } from "./types.js";

export interface PayClientOptions {
  /** URL de base de tes routes, ex. "/api/pay" ou "https://api.shop.sn/pay" (sans slash final). */
  baseUrl: string;
  /** fetch à utiliser (défaut : globalThis.fetch). Utile pour les tests et le SSR. */
  fetch?: typeof fetch;
  /**
   * En-têtes ajoutés à chaque requête (ex. Authorization). Peut être une fonction,
   * éventuellement asynchrone, appelée à chaque requête (jeton rafraîchi).
   */
  headers?: HeadersInit | (() => HeadersInit | Promise<HeadersInit>);
  /** "include" pour envoyer les cookies de session à une autre origine. */
  credentials?: RequestCredentials;
  /** Délai par requête en ms (défaut 15000). */
  timeoutMs?: number;
}

export interface RequestOptions {
  signal?: AbortSignal;
  /** Envoyé en en-tête Idempotency-Key (à toi de le lire côté Go si tu veux dédupliquer). */
  idempotencyKey?: string;
}

export interface WaitOptions {
  /** Pause initiale entre deux lectures (défaut 2000 ms) ; elle croît de 1,5× jusqu'à maxIntervalMs. */
  intervalMs?: number;
  maxIntervalMs?: number; // défaut 8000
  /** Durée totale max (défaut 5 min). Dépassée : PayTimeoutError (le paiement peut encore aboutir). */
  timeoutMs?: number;
  signal?: AbortSignal;
  /**
   * Condition d'arrêt. Défaut : statut différent de "pending" (donc aussi "authorized" : le client
   * a payé, la capture se fera plus tard). Passe `(p) => isFinal(p.status)` pour attendre l'encaissement.
   */
  until?: (p: Payment) => boolean;
  onUpdate?: (p: Payment) => void;
  /** Injectables pour les tests. */
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  now?: () => number;
}

export interface PayClient {
  /**
   * Demande un checkout. `body` est une INTENTION opaque (ex. {orderId}) : le
   * backend décide du montant. N'envoie jamais un prix de confiance.
   */
  createCheckout(body?: object, opts?: RequestOptions): Promise<Checkout>;
  getPayment(provider: string, id: string, opts?: RequestOptions): Promise<Payment>;
  /** Relit le paiement jusqu'à un état terminal. Tolère jusqu'à 5 erreurs réseau/503 consécutives. */
  waitForPayment(provider: string, id: string, opts?: WaitOptions): Promise<Payment>;
  /** Redirige le navigateur vers la page de paiement. Refuse tout ce qui n'est pas https. */
  redirectToCheckout(target: Checkout | string, navigate?: (url: string) => void): void;
}

function defaultSleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const t = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(t);
      reject(signal!.reason);
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

function isObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

// Retire les slashes finaux en O(n) : pas de regex (évite un ReDoS polynomial
// signalé par CodeQL sur /\/+$/ quand l'URL vient de l'appelant).
function trimTrailingSlashes(s: string): string {
  let end = s.length;
  while (end > 0 && s.charCodeAt(end - 1) === 47 /* "/" */) end--;
  return end === s.length ? s : s.slice(0, end);
}

export function createPayClient(options: PayClientOptions): PayClient {
  const base = trimTrailingSlashes(options.baseUrl);
  const timeoutMs = options.timeoutMs ?? 15_000;

  async function request(method: "GET" | "POST", path: string, body: object | undefined, opts: RequestOptions = {}): Promise<unknown> {
    const f = options.fetch ?? globalThis.fetch;
    if (!f) throw new PayError(0, "network_error", "no fetch implementation available");

    const headers = new Headers(typeof options.headers === "function" ? await options.headers() : options.headers);
    headers.set("Accept", "application/json");
    if (body !== undefined) headers.set("Content-Type", "application/json");
    if (opts.idempotencyKey) headers.set("Idempotency-Key", opts.idempotencyKey);

    const timeout = AbortSignal.timeout(timeoutMs);
    const signal = opts.signal ? AbortSignal.any([opts.signal, timeout]) : timeout;

    let res: Response;
    try {
      res = await f(base + path, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        credentials: options.credentials,
        signal,
      });
    } catch (e) {
      if (opts.signal?.aborted) throw opts.signal.reason ?? e; // annulation voulue : on la laisse passer telle quelle
      if (timeout.aborted) throw new PayError(0, "request_timeout", `request timed out after ${timeoutMs} ms`);
      throw new PayError(0, "network_error", e instanceof Error ? e.message : "network error");
    }

    const text = await res.text().catch(() => "");
    let json: unknown;
    let parsed = true;
    try {
      json = text ? JSON.parse(text) : undefined;
    } catch {
      parsed = false;
    }

    if (!res.ok) {
      const err = isObject(json) && isObject(json["error"]) ? json["error"] : undefined;
      const code = err && typeof err["code"] === "string" ? err["code"] : `http_${res.status}`;
      const message = err && typeof err["message"] === "string" ? err["message"] : res.statusText || `HTTP ${res.status}`;
      throw new PayError(res.status, code, message);
    }
    if (!parsed) throw new PayError(res.status, "invalid_response", "the payment backend returned a body that is not JSON");
    return json;
  }

  const client: PayClient = {
    async createCheckout(body = {}, opts) {
      return parseCheckout(await request("POST", "/checkouts", body, opts));
    },

    async getPayment(provider, id, opts) {
      const path = `/payments/${encodeURIComponent(provider)}/${encodeURIComponent(id)}`;
      return parsePayment(await request("GET", path, undefined, opts));
    },

    async waitForPayment(provider, id, o = {}) {
      const sleep = o.sleep ?? defaultSleep;
      const now = o.now ?? Date.now;
      const done = o.until ?? ((p: Payment) => isSettled(p.status));
      const max = o.maxIntervalMs ?? 8000;
      const deadline = now() + (o.timeoutMs ?? 300_000);
      let wait = o.intervalMs ?? 2000;
      let failures = 0;
      let last: Payment | undefined;

      for (;;) {
        o.signal?.throwIfAborted();
        try {
          last = await client.getPayment(provider, id, { signal: o.signal });
          failures = 0;
          o.onUpdate?.(last);
          if (done(last)) return last;
        } catch (e) {
          // une panne passagère ne doit pas faire croire que le paiement a échoué
          if (!(e instanceof PayError && e.retryable && ++failures <= 5)) throw e;
        }
        const remaining = deadline - now();
        if (remaining <= 0) throw new PayTimeoutError(last);
        await sleep(Math.min(wait, remaining), o.signal);
        wait = Math.min(Math.round(wait * 1.5), max);
      }
    },

    redirectToCheckout(target, navigate) {
      const raw = typeof target === "string" ? target : target.url;
      let u: URL;
      try {
        u = new URL(raw);
      } catch {
        throw new PayError(0, "invalid_response", "checkout URL is not a valid URL");
      }
      const local = u.hostname === "localhost" || u.hostname === "127.0.0.1";
      if (u.protocol !== "https:" && !(u.protocol === "http:" && local)) {
        throw new PayError(0, "invalid_response", `refusing to redirect to a ${u.protocol} URL`);
      }
      (navigate ?? ((url: string) => globalThis.location.assign(url)))(u.toString());
    },
  };
  return client;
}
