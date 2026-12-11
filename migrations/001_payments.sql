-- À copier dans les migrations de ton app (qlx : migrations/*.sql, puis `qlx gen`).
-- La lib pay ne touche jamais à ta base : c'est ton service qui écrit ces tables
-- depuis WebhookHandler.OnEvent et depuis tes handlers de checkout.
-- Prérequis : 000_uuidv7.sql (uuidv7() natif en PostgreSQL 18+, sinon la fonction de repli).
-- Les identifiants sont des UUID v7 : adapte le type si les tiens sont autres, et le nom de la
-- colonne propriétaire (tenant_id, shop_id, org_id...) à tes conventions.

CREATE TABLE payments (
    id                  uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id           uuid,                          -- marchand / organisation (multi-tenant)
    provider            text        NOT NULL,          -- 'wave', 'stripe'...
    provider_payment_id text        NOT NULL,          -- Checkout.ID (cos-..., cs_...)
    reference           text        NOT NULL,          -- CheckoutRequest.Reference (ta commande/facture)
    amount              bigint      NOT NULL CHECK (amount > 0), -- unités minimales (XOF: francs)
    currency            char(3)     NOT NULL,
    status              text        NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending','authorized','succeeded','failed','expired','canceled','refunded')),
    checkout_url        text,
    expires_at          timestamptz,
    failure_code        text,                          -- dernière tentative échouée
    failure_message     text,
    transaction_id      text,                          -- id visible par le client (Wave)
    paid_at             timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, provider_payment_id)
);

CREATE INDEX payments_reference_idx ON payments (reference);
-- file de réconciliation : checkouts encore ouverts à relire via GetPayment
CREATE INDEX payments_pending_idx ON payments (created_at) WHERE status = 'pending';

-- Idempotence des webhooks : la clé primaire fait le travail.
--   INSERT INTO payment_events (...) VALUES (...) ON CONFLICT DO NOTHING
--   → 0 ligne affectée = doublon, on répond 200 sans retraiter.
-- À exécuter dans la MÊME transaction que la mise à jour de `payments`.
CREATE TABLE payment_events (
    provider    text        NOT NULL,
    event_id    text        NOT NULL,                  -- pay.Event.ID
    type        text        NOT NULL,                  -- 'payment.succeeded'...
    payment_id  uuid        REFERENCES payments (id),
    payload     jsonb       NOT NULL,                  -- pay.Event.Raw, pour audit/rejeu
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, event_id)
);

-- Transition d'état sûre face aux webhooks en désordre (équivalent de Status.CanTransitionTo) :
--   UPDATE payments SET status = 'succeeded', paid_at = $2, updated_at = now()
--   WHERE provider = $3 AND provider_payment_id = $1
--     AND status IN ('pending','authorized','failed','expired','canceled');   -- un succès confirmé l'emporte toujours
-- Capture manuelle (Adyen) : 'authorized' = fonds réservés, PAS encaissés. Ne livre qu'à 'succeeded'.
