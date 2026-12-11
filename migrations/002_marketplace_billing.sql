-- Tables pour marketplace/ (grand livre, reversements, remboursements, litiges) et billing/ (abonnements).
-- À copier dans tes migrations qlx. La lib ne touche jamais à la base : ces tables sont à TOI.
-- Prérequis : 000_uuidv7.sql. Les identifiants (vendeurs, abonnements, clients) sont des UUID v7 : ils entrent
-- dans les clés d'idempotence (sale:<commande>:<vendeur>, po:<commande>:<vendeur>, sub_<id>_...), donc ils doivent
-- être UNIQUES ENTRE TENANTS. Des numéros par tenant (1001, 1002...) entreraient en collision, et
-- ON CONFLICT DO NOTHING cacherait la perte. Adapte le type si les tiens sont autres, mais garde cette propriété.

-- ── Grand livre (marketplace.Entry) ─────────────────────────────────────────
-- La clé primaire = marketplace.Entry.Key : déterministe, donc un webhook rejoué ou un
-- recalcul n'écrit jamais deux fois la même écriture (INSERT ... ON CONFLICT DO NOTHING).
CREATE TABLE ledger_entries (
    key         text        PRIMARY KEY,
    account     text        NOT NULL,                 -- 'platform' ou 'seller:<id>'
    kind        text        NOT NULL,                 -- sale, fee, refund, refund_fee, dispute, dispute_reversal, payout, payout_reversed
    amount      bigint      NOT NULL,                 -- signé, en unités minimales
    currency    char(3)     NOT NULL,
    ref         text        NOT NULL,                 -- commande / remboursement / litige / reversement
    at          timestamptz NOT NULL
);
CREATE INDEX ledger_entries_account_idx ON ledger_entries (account, at);

-- Solde d'un vendeur (même règle que marketplace.Balance) :
--   SELECT account, SUM(amount) FROM ledger_entries WHERE currency = 'XOF' GROUP BY account;
-- Disponible pour reversement (même règle que marketplace.Available, délai de sécurité 7 jours) :
--   SELECT GREATEST(0, SUM(amount) FILTER (WHERE amount < 0 OR at <= now() - interval '7 days'))
--   FROM ledger_entries WHERE account = 'seller:<id>' AND currency = 'XOF';

-- ── Reversements aux vendeurs ───────────────────────────────────────────────
-- 'reserved' est posé AVANT l'appel au provider : c'est le claim de marketplace.Execute.
--   INSERT INTO payouts (reference, seller_id, provider, amount, currency, status)
--   VALUES ($1, $2, $3, $4, $5, 'reserved') ON CONFLICT (reference) DO NOTHING;
--   → 1 ligne insérée = tu paies ; 0 = déjà réservé, tu sautes.
-- Un reversement 'ambiguous' (pay.ErrAmbiguous : timeout/5xx sur PayDunya) ne doit JAMAIS être
-- rejoué automatiquement : vérifie le tableau de bord du provider, puis passe-le à succeeded ou failed.
CREATE TABLE payouts (
    reference          text        PRIMARY KEY,       -- "po:<commande>:<vendeur>" ou "po:<vendeur>:<période>"
    seller_id          uuid        NOT NULL,
    provider           text        NOT NULL,
    provider_payout_id text,
    amount             bigint      NOT NULL CHECK (amount > 0),
    currency           char(3)     NOT NULL,
    status             text        NOT NULL DEFAULT 'reserved'
                       CHECK (status IN ('reserved','pending','succeeded','failed','reversed','ambiguous')),
    failure_code       text,
    failure_message    text,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX payouts_seller_idx ON payouts (seller_id, created_at);
CREATE INDEX payouts_attention_idx ON payouts (status) WHERE status IN ('reserved','pending','ambiguous');

-- ── Remboursements et litiges (événements refund.* / dispute.*) ─────────────
-- transaction_id = pay.Payment.TransactionID du paiement d'origine (PSP reference Adyen,
-- PaymentIntent Stripe...) : stocke-le sur `payments` quand payment.succeeded arrive.
CREATE TABLE refunds (
    provider       text        NOT NULL,
    refund_id      text        NOT NULL,              -- pay.Refund.ID
    transaction_id text        NOT NULL,
    amount         bigint      NOT NULL,
    currency       char(3)     NOT NULL,
    status         text        NOT NULL CHECK (status IN ('succeeded','failed')),
    reason         text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, refund_id)
);

CREATE TABLE disputes (
    provider        text        NOT NULL,
    dispute_id      text        NOT NULL,             -- pay.Dispute.ID
    transaction_id  text        NOT NULL,
    amount          bigint      NOT NULL,
    currency        char(3)     NOT NULL,
    status          text        NOT NULL CHECK (status IN ('open','won','lost')),
    reason          text,
    funds_withdrawn boolean     NOT NULL DEFAULT false,
    respond_by      timestamptz,                      -- date limite pour contester
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, dispute_id)
);
CREATE INDEX disputes_open_idx ON disputes (respond_by) WHERE status = 'open';

-- ── Abonnements (billing.Subscription) ──────────────────────────────────────
CREATE TABLE subscriptions (
    id                   uuid        PRIMARY KEY DEFAULT uuidv7(),   -- ou uuid.NewV7() côté Go : billing.New(id, ...) en a besoin avant l'insertion
    customer_id          uuid        NOT NULL,
    plan_id              text        NOT NULL,          -- plan ACTUEL : change à chaque phase
    status               text        NOT NULL
                         CHECK (status IN ('incomplete','trialing','active','past_due','expired','canceled')),
    anchor               timestamptz NOT NULL,
    trial_end            timestamptz,
    epoch                integer     NOT NULL DEFAULT 0,    -- phase du calendrier : +1 à chaque réactivation ou changement de plan
    carry                timestamptz,                       -- couverture reportée d'un changement de plan programmé
    credit               bigint      NOT NULL DEFAULT 0,    -- crédit déduit des prochaines factures (temps non utilisé)
    pending_change       jsonb,                             -- billing.PlanChange en attente (programmé ou facture impayée)
    paid_periods         integer     NOT NULL DEFAULT 0,
    invoiced_periods     integer     NOT NULL DEFAULT 0,
    reminders_sent       integer     NOT NULL DEFAULT 0,
    cancel_at_period_end boolean     NOT NULL DEFAULT false,
    canceled_at          timestamptz,
    created_at           timestamptz NOT NULL DEFAULT now()
);
-- Le cron appelle Subscription.Evaluate sur les abonnements non terminaux :
CREATE INDEX subscriptions_live_idx ON subscriptions (status) WHERE status NOT IN ('canceled','expired');

-- Factures émises (une par période) : retrouve le lien pour la relance.
CREATE TABLE subscription_invoices (
    reference       text        PRIMARY KEY,          -- billing.Reference(...) = CheckoutRequest.Reference
    subscription_id uuid        NOT NULL REFERENCES subscriptions (id),
    period          integer     NOT NULL,
    period_start    timestamptz NOT NULL,
    period_end      timestamptz NOT NULL,
    amount          bigint      NOT NULL,
    currency        char(3)     NOT NULL,
    checkout_id     text,
    checkout_url    text,
    created_at      timestamptz NOT NULL DEFAULT now()
);
