-- Minimal webhook-database tables for the PG tests. The rules (public.claim,
-- get_member_claims_*, patreon.member, message_user_id) come from the snapshot
-- in CLAIMS_TEST_SNAPSHOT; dropping public.tier takes claim and both functions with it.
DROP SCHEMA IF EXISTS patreon, manual, billing, pass CASCADE;
DROP TABLE IF EXISTS public.tier CASCADE;
DROP TABLE IF EXISTS public.price, public.price_x, public.tier_trial CASCADE;
CREATE SCHEMA patreon;
CREATE SCHEMA manual;
CREATE SCHEMA billing;
CREATE TABLE patreon.message (
    message_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    payload jsonb NOT NULL,
    event text NOT NULL,
    signature bytea NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX created_at_idx ON patreon.message (created_at);
CREATE TABLE public.tier (
    tier_id smallint PRIMARY KEY,
    name text NOT NULL,
    download_rate bigint,
    embed_noads boolean NOT NULL DEFAULT false,
    site_noads boolean NOT NULL DEFAULT false,
    vault_points bigint
);
CREATE TABLE manual.member (email text PRIMARY KEY, tier_id smallint NOT NULL, expire_at timestamptz);
CREATE TABLE billing.member (
    email text NOT NULL, tier_id smallint NOT NULL, expire_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (email, tier_id)
);
CREATE TABLE public.price (
    tier_id smallint NOT NULL, period_days integer NOT NULL, trial_days smallint NOT NULL DEFAULT 0,
    PRIMARY KEY (tier_id, period_days)
);
CREATE TABLE public.tier_trial (
    tier_id smallint NOT NULL, kind smallint NOT NULL, enabled boolean NOT NULL DEFAULT false,
    resources smallint NOT NULL, days smallint NOT NULL, max_gb integer, rate bigint,
    PRIMARY KEY (tier_id, kind)
);
