import assert from "node:assert/strict";
import { test } from "node:test";
import { createPayClient, isFinal, isSettled, parseCheckout, parsePayment, PayError, PayTimeoutError } from "../src/index.js";
import { fakeFetch, fixture } from "./helpers.js";

const base = "https://api.shop.sn/pay";

// ---- contrat partagé avec le backend Go -----------------------------------

test("les fixtures du contrat Go sont acceptées par les guards", () => {
  assert.deepEqual(parseCheckout(fixture("checkout.json")), fixture("checkout.json"));
  assert.deepEqual(parsePayment(fixture("payment.json")), fixture("payment.json"));
  // champs omis par le backend (omitzero) : optionnels côté TypeScript
  const pending = parsePayment(fixture("payment_pending.json"));
  assert.equal(pending.status, "pending");
  assert.equal(pending.paidAt, undefined);
  assert.equal(pending.transactionId, undefined);
  // capture manuelle : fonds réservés, pas encaissés
  const authorized = parsePayment(fixture("payment_authorized.json"));
  assert.equal(authorized.status, "authorized");
  assert.equal(authorized.transactionId, "8535");
});

test("authorized n'est ni terminal ni en attente du client", () => {
  assert.equal(isFinal("pending"), false);
  assert.equal(isFinal("authorized"), false);
  for (const s of ["succeeded", "failed", "expired", "canceled", "refunded"] as const) assert.equal(isFinal(s), true, s);
  assert.equal(isSettled("pending"), false);
  for (const s of ["authorized", "succeeded", "failed", "expired", "canceled", "refunded"] as const) assert.equal(isSettled(s), true, s);
});

test("les guards refusent une réponse qui ne respecte pas le contrat", () => {
  const code = (f: () => unknown) => {
    try {
      f();
    } catch (e) {
      return e instanceof PayError ? e.code : "other";
    }
    return "no error";
  };
  assert.equal(code(() => parseCheckout({ provider: "wave", id: "x" })), "invalid_response"); // pas d'url
  assert.equal(code(() => parseCheckout("oops")), "invalid_response");
  assert.equal(code(() => parsePayment({ provider: "w", id: "x", status: "paid" })), "invalid_response"); // statut inconnu
  assert.equal(code(() => parsePayment({ provider: "w", id: "x", status: "pending", amount: { amount: 1.5, currency: "EUR" } })), "invalid_response");
  assert.equal(code(() => parsePayment({ provider: "w", id: 7, status: "pending" })), "invalid_response");
});

// ---- createCheckout --------------------------------------------------------

test("createCheckout envoie l'intention en JSON et renvoie le checkout validé", async () => {
  const { fetch, calls } = fakeFetch([{ status: 201, json: fixture("checkout.json") }]);
  const pay = createPayClient({
    baseUrl: base + "///", // slashes finaux tolérés (sans regex, cf. ReDoS)
    fetch,
    credentials: "include",
    headers: async () => ({ Authorization: "Bearer t0ken" }),
  });
  const co = await pay.createCheckout({ orderId: "42" }, { idempotencyKey: "k-1" });

  assert.equal(co.url, "https://pay.wave.com/c/cos-18qq25rgr100a");
  const c = calls[0]!;
  assert.equal(c.url, `${base}/checkouts`);
  assert.equal(c.method, "POST");
  assert.equal(c.body, '{"orderId":"42"}');
  assert.equal(c.headers.get("content-type"), "application/json");
  assert.equal(c.headers.get("authorization"), "Bearer t0ken");
  assert.equal(c.headers.get("idempotency-key"), "k-1");
  assert.equal(c.credentials, "include");
});

// ---- erreurs ---------------------------------------------------------------

test("les erreurs du backend deviennent des PayError au code stable", async () => {
  const err = fixture("error.json") as { error: { code: string; message: string } };
  const { fetch } = fakeFetch([{ status: 422, json: err }]);
  const pay = createPayClient({ baseUrl: base, fetch });
  await assert.rejects(pay.createCheckout({}), (e: unknown) => {
    assert.ok(e instanceof PayError);
    assert.equal(e.status, 422);
    assert.equal(e.code, "unsupported");
    assert.equal(e.message, err.error.message);
    assert.equal(e.retryable, false);
    return true;
  });
});

test("503 et 429 sont réessayables, 4xx ne l'est pas, corps non JSON → http_<statut>", async () => {
  for (const [status, retryable] of [[503, true], [429, true], [400, false], [500, false]] as const) {
    const { fetch } = fakeFetch([{ status, text: "<html>bad gateway</html>" }]);
    const pay = createPayClient({ baseUrl: base, fetch });
    await assert.rejects(pay.getPayment("wave", "x"), (e: unknown) => {
      assert.ok(e instanceof PayError);
      assert.equal(e.code, `http_${status}`);
      assert.equal(e.retryable, retryable, `status ${status}`);
      return true;
    });
  }
});

test("panne réseau → network_error réessayable ; 200 non JSON → invalid_response", async () => {
  const down = createPayClient({ baseUrl: base, fetch: fakeFetch([new TypeError("fetch failed")]).fetch });
  await assert.rejects(down.getPayment("wave", "x"), (e: unknown) => {
    assert.ok(e instanceof PayError);
    assert.equal(e.code, "network_error");
    assert.equal(e.retryable, true);
    return true;
  });
  const junk = createPayClient({ baseUrl: base, fetch: fakeFetch([{ status: 200, text: "not json" }]).fetch });
  await assert.rejects(junk.getPayment("wave", "x"), (e: unknown) => e instanceof PayError && e.code === "invalid_response");
});

test("une annulation voulue (AbortSignal) n'est pas déguisée en erreur réseau", async () => {
  const ac = new AbortController();
  const f = (async (_u: unknown, init?: RequestInit) =>
    new Promise<Response>((_res, rej) => init?.signal?.addEventListener("abort", () => rej(init.signal!.reason)))) as typeof fetch;
  const pay = createPayClient({ baseUrl: base, fetch: f });
  const p = pay.getPayment("wave", "x", { signal: ac.signal });
  ac.abort(new Error("user left the page"));
  await assert.rejects(p, (e: unknown) => e instanceof Error && e.message === "user left the page" && !(e instanceof PayError));
});

test("un délai par requête dépassé → request_timeout", async () => {
  // un vrai fetch garde un socket ouvert ; le faux garde un timer pour que la boucle d'événements reste vivante
  const f = (async (_u: unknown, init?: RequestInit) =>
    new Promise<Response>((_res, rej) => {
      const keepAlive = setTimeout(() => {}, 5_000);
      init?.signal?.addEventListener("abort", () => {
        clearTimeout(keepAlive);
        rej(init.signal!.reason);
      });
    })) as typeof fetch;
  const pay = createPayClient({ baseUrl: base, fetch: f, timeoutMs: 20 });
  await assert.rejects(pay.getPayment("wave", "x"), (e: unknown) => e instanceof PayError && e.code === "request_timeout" && e.retryable);
});

// ---- getPayment ------------------------------------------------------------

test("getPayment encode les segments d'URL", async () => {
  const { fetch, calls } = fakeFetch([{ json: fixture("payment.json") }]);
  const pay = createPayClient({ baseUrl: base, fetch });
  const p = await pay.getPayment("wave", "cos/1 2?x=#");
  assert.equal(p.status, "succeeded");
  assert.equal(calls[0]!.url, `${base}/payments/wave/cos%2F1%202%3Fx%3D%23`);
  assert.equal(calls[0]!.method, "GET");
  assert.equal(calls[0]!.body, undefined);
});

// ---- redirectToCheckout ----------------------------------------------------

test("redirectToCheckout n'accepte que https (ou http en local)", () => {
  const pay = createPayClient({ baseUrl: base, fetch: fakeFetch([{ json: {} }]).fetch });
  const seen: string[] = [];
  const nav = (u: string) => seen.push(u);

  pay.redirectToCheckout("https://pay.wave.com/c/cos-1", nav);
  pay.redirectToCheckout({ provider: "wave", id: "x", url: "http://localhost:4010/mock" }, nav);
  assert.deepEqual(seen, ["https://pay.wave.com/c/cos-1", "http://localhost:4010/mock"]);

  for (const bad of ["javascript:alert(1)", "http://evil.example/pay", "data:text/html,x", "/relative", "not a url"]) {
    assert.throws(() => pay.redirectToCheckout(bad, nav), (e: unknown) => e instanceof PayError && e.code === "invalid_response", bad);
  }
  assert.equal(seen.length, 2, "rien d'autre ne doit avoir navigué");
});

// ---- waitForPayment --------------------------------------------------------

function clock() {
  let t = 0;
  const sleeps: number[] = [];
  return {
    sleeps,
    now: () => t,
    sleep: async (ms: number) => {
      sleeps.push(ms);
      t += ms;
    },
  };
}

const pending = { provider: "wave", id: "x", status: "pending" };
const succeeded = { provider: "wave", id: "x", status: "succeeded" };

test("waitForPayment relit jusqu'à un état terminal, avec backoff plafonné", async () => {
  const { fetch, calls } = fakeFetch([{ json: pending }, { json: pending }, { json: pending }, { json: pending }, { json: succeeded }]);
  const pay = createPayClient({ baseUrl: base, fetch });
  const c = clock();
  const seen: string[] = [];
  const p = await pay.waitForPayment("wave", "x", { ...c, intervalMs: 1000, maxIntervalMs: 2000, onUpdate: (u) => seen.push(u.status) });

  assert.equal(p.status, "succeeded");
  assert.equal(calls.length, 5);
  assert.deepEqual(seen, ["pending", "pending", "pending", "pending", "succeeded"]);
  assert.deepEqual(c.sleeps, [1000, 1500, 2000, 2000]); // ×1,5 puis plafond
});

test("waitForPayment s'arrête aussi sur failed/expired et respecte `until`", async () => {
  const pay = createPayClient({ baseUrl: base, fetch: fakeFetch([{ json: { ...pending, status: "expired" } }]).fetch });
  assert.equal((await pay.waitForPayment("wave", "x", clock())).status, "expired");

  const pay2 = createPayClient({ baseUrl: base, fetch: fakeFetch([{ json: pending }, { json: { ...pending, reference: "r" } }]).fetch });
  const p = await pay2.waitForPayment("wave", "x", { ...clock(), until: (u) => u.reference === "r" });
  assert.equal(p.reference, "r");
});

test("waitForPayment tolère les pannes passagères mais pas les erreurs définitives", async () => {
  const flaky = createPayClient({
    baseUrl: base,
    fetch: fakeFetch([new TypeError("offline"), { status: 503, text: "" }, { json: succeeded }]).fetch,
  });
  assert.equal((await flaky.waitForPayment("wave", "x", clock())).status, "succeeded");

  const gone = createPayClient({ baseUrl: base, fetch: fakeFetch([{ status: 404, json: { error: { code: "not_found", message: "payment not found" } } }]).fetch });
  await assert.rejects(gone.waitForPayment("wave", "x", clock()), (e: unknown) => e instanceof PayError && e.code === "not_found");

  const dead = createPayClient({ baseUrl: base, fetch: fakeFetch([new TypeError("offline")]).fetch });
  await assert.rejects(dead.waitForPayment("wave", "x", clock()), (e: unknown) => e instanceof PayError && e.code === "network_error", "6e échec consécutif : on abandonne");
});

test("waitForPayment: délai dépassé → PayTimeoutError avec le dernier état", async () => {
  const pay = createPayClient({ baseUrl: base, fetch: fakeFetch([{ json: pending }]).fetch });
  const c = clock();
  await assert.rejects(pay.waitForPayment("wave", "x", { ...c, intervalMs: 1000, timeoutMs: 3500 }), (e: unknown) => {
    assert.ok(e instanceof PayTimeoutError);
    assert.equal(e.code, "timeout");
    assert.equal(e.retryable, false);
    assert.equal(e.lastPayment?.status, "pending");
    return true;
  });
  assert.ok(c.now() <= 3500, "ne dort jamais au-delà du délai");
});

test("waitForPayment: AbortSignal interrompt l'attente", async () => {
  const pay = createPayClient({ baseUrl: base, fetch: fakeFetch([{ json: pending }]).fetch });
  const ac = new AbortController();
  const p = pay.waitForPayment("wave", "x", {
    signal: ac.signal,
    intervalMs: 60_000,
    onUpdate: () => ac.abort(new Error("stop")),
  });
  await assert.rejects(p, (e: unknown) => e instanceof Error && e.message === "stop");
});

test("waitForPayment s'arrête à `authorized` (le client a payé) sauf si on attend l'encaissement", async () => {
  const authorized = { ...pending, status: "authorized" };
  const quick = createPayClient({ baseUrl: base, fetch: fakeFetch([{ json: pending }, { json: authorized }]).fetch });
  assert.equal((await quick.waitForPayment("adyen-manual", "x", clock())).status, "authorized");

  // jusqu'à la capture : on continue tant que ce n'est pas terminal
  const { fetch, calls } = fakeFetch([{ json: authorized }, { json: authorized }, { json: succeeded }]);
  const patient = createPayClient({ baseUrl: base, fetch });
  const p = await patient.waitForPayment("adyen-manual", "x", { ...clock(), until: (u) => isFinal(u.status) });
  assert.equal(p.status, "succeeded");
  assert.equal(calls.length, 3);
});
