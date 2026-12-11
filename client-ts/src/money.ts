import type { Money } from "./types.js";

const ZERO = new Set(["XOF", "XAF", "XPF", "KMF", "DJF", "GNF", "BIF", "RWF", "UGX", "JPY", "KRW", "VND", "CLP", "PYG", "VUV"]);
const THREE = new Set(["BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND"]);

/** Nombre de décimales de la devise : 0 pour XOF, 2 pour EUR, 3 pour TND (comme le backend Go). */
export function exponent(currency: string): 0 | 2 | 3 {
  const c = currency.toUpperCase();
  return ZERO.has(c) ? 0 : THREE.has(c) ? 3 : 2;
}

/** Convertit en unité principale pour l'AFFICHAGE uniquement (5000 XOF → 5000 ; 1050 EUR → 10.5). */
export function toMajor(m: Money): number {
  return m.amount / 10 ** exponent(m.currency);
}

/** Formate pour l'utilisateur : formatMoney({amount: 1050, currency: "EUR"}, "fr-FR"). */
export function formatMoney(m: Money, locale?: string): string {
  const e = exponent(m.currency);
  return new Intl.NumberFormat(locale, {
    style: "currency",
    currency: m.currency.toUpperCase(),
    minimumFractionDigits: e,
    maximumFractionDigits: e,
  }).format(toMajor(m));
}
