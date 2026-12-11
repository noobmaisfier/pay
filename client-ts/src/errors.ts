import type { Payment } from "./types.js";

/**
 * Erreur normalisée. `code` est stable (à tester dans ton UI) ; `message` est
 * destiné au développeur, pas à l'utilisateur final.
 *
 * Codes du backend : invalid_json, body_too_large, unsupported, not_found,
 * provider_unavailable, provider_error, internal, ainsi que tes propres codes.
 * Codes générés ici : network_error, invalid_response, timeout, http_<statut>.
 */
export class PayError extends Error {
  readonly status: number;
  readonly code: string;
  /** Vrai si réessayer a du sens (réseau, 429, 503). */
  readonly retryable: boolean;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "PayError";
    this.status = status;
    this.code = code;
    this.retryable = status === 0 || status === 429 || status === 503;
  }
}

/** `waitForPayment` a dépassé son délai ; le paiement peut encore aboutir. */
export class PayTimeoutError extends PayError {
  /** Dernier état connu, s'il y en a eu un. */
  readonly lastPayment?: Payment;

  constructor(lastPayment?: Payment) {
    super(0, "timeout", "timed out while waiting for the payment to settle");
    this.name = "PayTimeoutError";
    this.lastPayment = lastPayment;
    (this as { retryable: boolean }).retryable = false;
  }
}
