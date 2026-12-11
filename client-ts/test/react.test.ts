import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ReactElement } from "react";
import TestRenderer, { act } from "react-test-renderer";
import type { PayClient, WaitOptions } from "../src/client.js";
import { PayError } from "../src/errors.js";
import { useCheckout, usePayment, type UseCheckoutResult, type UsePaymentResult } from "../src/react.js";
import type { Checkout, Payment } from "../src/types.js";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const pending: Payment = { provider: "wave", id: "x", status: "pending" };
const succeeded: Payment = { provider: "wave", id: "x", status: "succeeded" };
const checkout: Checkout = { provider: "wave", id: "x", url: "https://pay.wave.com/c/x" };

/** Client factice : on pilote à la main chaque étape du polling. */
function fakeClient() {
  const waits: { opts: WaitOptions; resolve: (p: Payment) => void; reject: (e: unknown) => void }[] = [];
  const redirected: Checkout[] = [];
  let createResult: () => Promise<Checkout> = async () => checkout;
  const client: PayClient = {
    createCheckout: () => createResult(),
    getPayment: async () => pending,
    waitForPayment: (_p, _i, opts = {}) => new Promise((resolve, reject) => waits.push({ opts, resolve, reject })),
    redirectToCheckout: (t) => redirected.push(typeof t === "string" ? { provider: "", id: "", url: t } : t),
  };
  return { client, waits, redirected, setCreate: (f: () => Promise<Checkout>) => (createResult = f) };
}

function render(el: ReactElement) {
  let r!: TestRenderer.ReactTestRenderer;
  act(() => {
    r = TestRenderer.create(el);
  });
  return r;
}

test("usePayment suit le paiement et passe loading à false à la fin", async () => {
  const { client, waits } = fakeClient();
  let latest!: UsePaymentResult;
  const C = () => {
    latest = usePayment(client, "wave", "x");
    return null;
  };
  const r = render(createElement(C));
  assert.equal(latest.loading, true);
  assert.equal(waits.length, 1);

  await act(async () => {
    waits[0]!.opts.onUpdate?.(pending);
  });
  assert.equal(latest.payment?.status, "pending");
  assert.equal(latest.loading, true);

  await act(async () => {
    waits[0]!.opts.onUpdate?.(succeeded);
    waits[0]!.resolve(succeeded);
  });
  assert.equal(latest.payment?.status, "succeeded");
  assert.equal(latest.loading, false);
  assert.equal(latest.error, undefined);
  r.unmount();
});

test("usePayment: erreur exposée, et rien n'est écrit après le démontage", async () => {
  const { client, waits } = fakeClient();
  let latest!: UsePaymentResult;
  const C = () => {
    latest = usePayment(client, "wave", "x");
    return null;
  };
  const r = render(createElement(C));
  await act(async () => {
    waits[0]!.reject(new PayError(404, "not_found", "payment not found"));
  });
  assert.equal(latest.error instanceof PayError && latest.error.code, "not_found");
  assert.equal(latest.loading, false);
  r.unmount();

  // démontage pendant la lecture : le signal est annulé, l'état ne bouge plus
  const second = fakeClient();
  let snapshot: UsePaymentResult | undefined;
  const D = () => {
    snapshot = usePayment(second.client, "wave", "y");
    return null;
  };
  const r2 = render(createElement(D));
  const signal = second.waits[0]!.opts.signal!;
  assert.equal(signal.aborted, false);
  act(() => r2.unmount());
  assert.equal(signal.aborted, true, "le démontage doit annuler la lecture");
  const before = snapshot;
  await act(async () => {
    second.waits[0]!.opts.onUpdate?.(succeeded);
    second.waits[0]!.resolve(succeeded);
  });
  assert.equal(snapshot, before, "aucun état écrit après le démontage");
});

test("usePayment ne lit rien sans id ou si enabled=false, et relit quand l'id change", async () => {
  const { client, waits } = fakeClient();
  let id: string | undefined;
  let enabled = true;
  const C = () => {
    usePayment(client, "wave", id, { enabled });
    return null;
  };
  const r = render(createElement(C));
  assert.equal(waits.length, 0, "pas d'id : pas de lecture");

  id = "a";
  enabled = false;
  act(() => r.update(createElement(C)));
  assert.equal(waits.length, 0, "désactivé : pas de lecture");

  enabled = true;
  id = "b";
  act(() => r.update(createElement(C)));
  assert.equal(waits.length, 1);
  id = "c";
  act(() => r.update(createElement(C)));
  assert.equal(waits.length, 2);
  assert.equal(waits[0]!.opts.signal!.aborted, true, "l'ancienne lecture est annulée quand l'id change");
  r.unmount();
});

test("useCheckout: start renvoie le checkout, expose l'erreur sans lever, et redirige", async () => {
  const { client, redirected, setCreate } = fakeClient();
  let latest!: UseCheckoutResult;
  const C = () => {
    latest = useCheckout(client);
    return null;
  };
  const r = render(createElement(C));
  assert.equal(latest.loading, false);

  let got: Checkout | undefined;
  await act(async () => {
    got = await latest.start({ orderId: "42" });
  });
  assert.equal(got?.url, checkout.url);
  assert.equal(latest.checkout?.id, "x");
  assert.equal(latest.loading, false);
  assert.equal(redirected.length, 0, "start ne redirige pas");

  await act(async () => {
    await latest.startAndRedirect({ orderId: "42" });
  });
  assert.deepEqual(redirected, [checkout]);

  setCreate(async () => {
    throw new PayError(422, "unsupported", "no payment method");
  });
  await act(async () => {
    got = await latest.start({});
  });
  assert.equal(got, undefined);
  assert.equal(latest.error instanceof PayError && latest.error.code, "unsupported");
  await act(async () => {
    await latest.startAndRedirect({});
  });
  assert.equal(redirected.length, 1, "pas de redirection quand la création échoue");
  r.unmount();
});
