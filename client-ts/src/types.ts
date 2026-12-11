/** Montant en unités minimales de la devise (XOF : francs ; EUR : centimes). Jamais de flottant. */
export interface Money {
  amount: number;
  /** ISO 4217 en majuscules : "XOF", "EUR". */
  currency: string;
}

/**
 * pending    : le client n'a pas fini de payer.
 * authorized : fonds réservés, PAS encaissés (capture manuelle) : ne livre rien.
 * succeeded  : encaissé.
 * failed | expired | canceled : terminaux, non payé. refunded : remboursé.
 */
export type PaymentStatus = "pending" | "authorized" | "succeeded" | "failed" | "expired" | "canceled" | "refunded";

/** Réponse de POST /checkouts : redirige le client vers `url`. */
export interface Checkout {
  provider: string;
  /** Identifiant de session chez le provider : sert à suivre le paiement. */
  id: string;
  url: string;
  /** ISO 8601, absent si le provider ne le donne pas. */
  expiresAt?: string;
}

/** Réponse de GET /payments/{provider}/{id}. Les champs vides sont absents. */
export interface Payment {
  provider: string;
  id: string;
  reference?: string;
  amount?: Money;
  status: PaymentStatus;
  failureCode?: string;
  failureMessage?: string;
  transactionId?: string;
  createdAt?: string;
  paidAt?: string;
}

/** Corps des réponses d'erreur du backend. */
export interface ApiErrorBody {
  error: { code: string; message: string };
}

/** `pending` et `authorized` peuvent encore changer ; tout autre statut est terminal (hors remboursement). */
export function isFinal(status: PaymentStatus): boolean {
  return status !== "pending" && status !== "authorized";
}

/**
 * Le client a terminé de son côté : tout sauf `pending`. C'est l'arrêt par défaut de
 * waitForPayment, car un paiement `authorized` peut attendre une capture pendant des
 * jours : le suivre jusqu'à `isFinal` ferait tourner le polling jusqu'au délai.
 */
export function isSettled(status: PaymentStatus): boolean {
  return status !== "pending";
}
