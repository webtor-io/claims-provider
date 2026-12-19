CREATE SCHEMA pass;
CREATE FUNCTION pass.fp(text) RETURNS bytea LANGUAGE plpgsql IMMUTABLE
    AS $$ BEGIN RETURN sha256(convert_to(lower(btrim($1)), 'UTF8')); END $$;
CREATE TABLE pass.link (
  link_id uuid PRIMARY KEY, code text NOT NULL UNIQUE, giver_payer_key text NOT NULL, giver_user_id text NOT NULL,
  giver_tier_id smallint NOT NULL, pass_tier_id smallint NOT NULL, pass_days smallint NOT NULL CHECK (pass_days > 0),
  created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL, redeemed_at timestamptz,
  recipient_user_id text, recipient_fp bytea, pass_expires_at timestamptz, revoked_at timestamptz, end_announced_at timestamptz,
  CHECK ((redeemed_at IS NULL) = (recipient_fp IS NULL) AND (redeemed_at IS NULL) = (pass_expires_at IS NULL))
);
CREATE UNIQUE INDEX link_recipient_fp_uq ON pass.link (recipient_fp) WHERE recipient_fp IS NOT NULL;
CREATE TABLE pass.paid_stub (email text, patreon_user_id text, tier_id smallint NOT NULL, payer_key text NOT NULL);
CREATE FUNCTION pass.paid_tier(email text, patreon_user_id text) RETURNS TABLE (tier_id smallint, payer_key text)
    LANGUAGE sql STABLE AS $$
    SELECT s.tier_id, s.payer_key FROM pass.paid_stub s
     WHERE lower(s.email) = lower($1) OR s.patreon_user_id = $2
     ORDER BY s.tier_id DESC, s.payer_key LIMIT 1 $$;
