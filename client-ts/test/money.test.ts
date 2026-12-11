import assert from "node:assert/strict";
import { test } from "node:test";
import { exponent, formatMoney, toMajor } from "../src/index.js";

test("exponent suit les mêmes règles que le backend Go", () => {
  assert.equal(exponent("XOF"), 0);
  assert.equal(exponent("xof"), 0);
  assert.equal(exponent("EUR"), 2);
  assert.equal(exponent("TND"), 3);
});

test("toMajor et formatMoney", () => {
  assert.equal(toMajor({ amount: 5000, currency: "XOF" }), 5000);
  assert.equal(toMajor({ amount: 1050, currency: "EUR" }), 10.5);
  assert.equal(toMajor({ amount: 1234, currency: "TND" }), 1.234);
  const digits = (s: string) => s.replace(/\D/g, ""); // l'espacement dépend de la locale ICU
  assert.equal(digits(formatMoney({ amount: 15000, currency: "XOF" }, "fr-FR")), "15000");
  assert.equal(digits(formatMoney({ amount: 1050, currency: "EUR" }, "fr-FR")), "1050"); // 10,50 €
  assert.match(formatMoney({ amount: 1050, currency: "EUR" }, "fr-FR"), /10,50/);
});
