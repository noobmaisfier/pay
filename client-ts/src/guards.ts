import { PayError } from "./errors.js";
import type { Checkout, Money, Payment, PaymentStatus } from "./types.js";

const STATUSES: readonly PaymentStatus[] = ["pending", "authorized", "succeeded", "failed", "expired", "canceled", "refunded"];

function bad(what: string): never {
  throw new PayError(0, "invalid_response", `unexpected ${what} in response from the payment backend`);
}

function isObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function str(o: Record<string, unknown>, k: string, required: boolean): string | undefined {
  const v = o[k];
  if (v === undefined || v === null) {
    if (required) bad(`missing "${k}"`);
    return undefined;
  }
  if (typeof v !== "string") bad(`"${k}" (expected a string)`);
  return v;
}

function money(v: unknown): Money {
  if (!isObject(v) || typeof v["amount"] !== "number" || !Number.isInteger(v["amount"]) || typeof v["currency"] !== "string") {
    bad('"amount" (expected {amount: integer, currency: string})');
  }
  return { amount: v["amount"] as number, currency: v["currency"] as string };
}

/** Valide la réponse de POST /checkouts. */
export function parseCheckout(x: unknown): Checkout {
  if (!isObject(x)) bad("checkout");
  const url = str(x, "url", true)!;
  const out: Checkout = { provider: str(x, "provider", true)!, id: str(x, "id", true)!, url };
  const exp = str(x, "expiresAt", false);
  if (exp !== undefined) out.expiresAt = exp;
  return out;
}

/** Valide la réponse de GET /payments/{provider}/{id}. */
export function parsePayment(x: unknown): Payment {
  if (!isObject(x)) bad("payment");
  const status = str(x, "status", true)!;
  if (!STATUSES.includes(status as PaymentStatus)) bad(`status "${status}"`);
  const out: Payment = { provider: str(x, "provider", true)!, id: str(x, "id", true)!, status: status as PaymentStatus };
  for (const k of ["reference", "failureCode", "failureMessage", "transactionId", "createdAt", "paidAt"] as const) {
    const v = str(x, k, false);
    if (v !== undefined) out[k] = v;
  }
  if (x["amount"] !== undefined && x["amount"] !== null) out.amount = money(x["amount"]);
  return out;
}
