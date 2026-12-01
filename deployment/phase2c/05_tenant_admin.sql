-- Phase 2c — accounts that log into the tenant admin API, and the DID
-- (phone-number) ↔ tenant mapping the dialplan can join on.
--
-- Backwards compatible: nothing here changes the existing tenants row shape or
-- the data a running custompbx-host already reads/writes. The one effect on
-- the CDR path is the opt-in tenant_can_place_call() usage in the dialplan.

CREATE TABLE IF NOT EXISTS tenant_users (
    id              SERIAL PRIMARY KEY,
    tenant_id       INTEGER REFERENCES tenants(id) ON DELETE CASCADE,
    username        VARCHAR(64)  NOT NULL,
    password_hash   VARCHAR(255) NOT NULL,
    role            VARCHAR(16)  NOT NULL
        CHECK (role IN ('superadmin', 'tenant_admin')),
    display_name    VARCHAR(128),
    enabled         BOOLEAN      NOT NULL DEFAULT true,
    last_login_at   TIMESTAMPTZ,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    CONSTRAINT tenant_users_username_unique UNIQUE (username),
    CONSTRAINT tenant_users_role_shape CHECK (
        (role = 'superadmin' AND tenant_id IS NULL) OR
        (role = 'tenant_admin' AND tenant_id IS NOT NULL)
    )
);
CREATE INDEX IF NOT EXISTS tenant_users_tenant_idx ON tenant_users(tenant_id);

CREATE OR REPLACE FUNCTION tenant_users_touch_updated_at()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN NEW.updated_at := now(); RETURN NEW; END; $$;
DROP TRIGGER IF EXISTS trg_tenant_users_updated_at ON tenant_users;
CREATE TRIGGER trg_tenant_users_updated_at BEFORE UPDATE ON tenant_users
    FOR EACH ROW EXECUTE FUNCTION tenant_users_touch_updated_at();

-- Session store. JWT would be nicer but a DB-backed cookie is auditable and
-- lets us revoke on suspend. The API never trusts a session that doesn't
-- resolve to an enabled tenant_users row with an enabled tenant.
CREATE TABLE IF NOT EXISTS tenant_sessions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         INTEGER NOT NULL REFERENCES tenant_users(id) ON DELETE CASCADE,
    issued_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at      TIMESTAMPTZ NOT NULL,
    remote_addr     VARCHAR(64),
    user_agent      VARCHAR(255)
);
CREATE INDEX IF NOT EXISTS tenant_sessions_user_idx ON tenant_sessions(user_id);
CREATE INDEX IF NOT EXISTS tenant_sessions_expiry_idx ON tenant_sessions(expires_at);

-- Phone number ↔ tenant. direction = 'inbound' maps incoming PSTN to a tenant;
-- 'outbound' marks a CLI the tenant may present as caller-id; 'both' = both.
-- The dialplan can resolve a DID to its tenant with a single indexed lookup.
CREATE TABLE IF NOT EXISTS tenant_dids (
    id              SERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL REFERENCES tenants(id) ON DELETE RESTRICT,
    number          VARCHAR(32)  NOT NULL,
    direction       VARCHAR(16)  NOT NULL DEFAULT 'both'
        CHECK (direction IN ('inbound', 'outbound', 'both')),
    description     VARCHAR(255),
    enabled         BOOLEAN      NOT NULL DEFAULT true,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    CONSTRAINT tenant_dids_number_unique UNIQUE (number)
);
CREATE INDEX IF NOT EXISTS tenant_dids_tenant_idx ON tenant_dids(tenant_id);
CREATE INDEX IF NOT EXISTS tenant_dids_number_idx ON tenant_dids(number);

-- Seed: DIDs the user has already declared belong to the default tenant.
INSERT INTO tenant_dids (tenant_id, number, direction, description)
SELECT t.id, v.number, 'both', v.description
FROM tenants t,
     (VALUES ('0963100026',  'Default callbot/oneconnect inbound+outbound CLI'),
             ('02899962638', 'Default landline for ext 1099')) AS v(number, description)
WHERE t.slug = 'default'
  AND NOT EXISTS (SELECT 1 FROM tenant_dids d WHERE d.number = v.number);

-- Add tenant_members: a join table so one tenant_admin can see several tenants
-- later (reseller case). For now the login flow uses tenant_users.tenant_id
-- directly; this is just the hook.
CREATE TABLE IF NOT EXISTS tenant_members (
    tenant_id   INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id     INTEGER NOT NULL REFERENCES tenant_users(id) ON DELETE CASCADE,
    role        VARCHAR(16) NOT NULL DEFAULT 'tenant_admin',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id)
);

-- Daily usage rollup: the dashboard reads from this instead of scanning cdr
-- every render. Filled by a cron inside the tenant-admin-api service; also
-- recomputed on demand. Not authoritative — the view tenant_call_metrics
-- stays the source of truth for the current day.
CREATE TABLE IF NOT EXISTS tenant_usage_daily (
    tenant_id       INTEGER     NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    bucket_day      DATE        NOT NULL,
    calls_total     INTEGER     NOT NULL DEFAULT 0,
    calls_inbound   INTEGER     NOT NULL DEFAULT 0,
    calls_outbound  INTEGER     NOT NULL DEFAULT 0,
    calls_answered  INTEGER     NOT NULL DEFAULT 0,
    minutes_total   NUMERIC(14, 2) NOT NULL DEFAULT 0,
    minutes_billable NUMERIC(14, 2) NOT NULL DEFAULT 0,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, bucket_day)
);
CREATE INDEX IF NOT EXISTS tenant_usage_daily_day_idx ON tenant_usage_daily(bucket_day DESC);

-- CDR has no explicit direction column — infer it from the destination
-- number shape. An all-numeric 3-5 digit destination is a local extension
-- ("inbound"); anything else is treated as outbound PSTN.
CREATE OR REPLACE FUNCTION cdr_direction_of(dst TEXT) RETURNS TEXT
    LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE WHEN dst ~ '^[0-9]{3,5}$' THEN 'inbound' ELSE 'outbound' END
$$;

CREATE OR REPLACE FUNCTION tenant_usage_rollup(p_tenant_id INTEGER, p_day DATE)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO tenant_usage_daily (tenant_id, bucket_day,
        calls_total, calls_inbound, calls_outbound, calls_answered,
        minutes_total, minutes_billable, updated_at)
    SELECT
        p_tenant_id,
        p_day,
        COUNT(*),
        COUNT(*) FILTER (WHERE cdr_direction_of(destination_number) = 'inbound'),
        COUNT(*) FILTER (WHERE cdr_direction_of(destination_number) = 'outbound'),
        COUNT(*) FILTER (WHERE answer_stamp IS NOT NULL),
        COALESCE(SUM(duration), 0)::NUMERIC / 60.0,
        COALESCE(SUM(billsec), 0)::NUMERIC / 60.0,
        now()
    FROM cdr
    WHERE tenant_id = p_tenant_id
      AND start_stamp >= p_day::timestamptz
      AND start_stamp <  (p_day + INTERVAL '1 day')::timestamptz
    ON CONFLICT (tenant_id, bucket_day) DO UPDATE SET
        calls_total      = EXCLUDED.calls_total,
        calls_inbound    = EXCLUDED.calls_inbound,
        calls_outbound   = EXCLUDED.calls_outbound,
        calls_answered   = EXCLUDED.calls_answered,
        minutes_total    = EXCLUDED.minutes_total,
        minutes_billable = EXCLUDED.minutes_billable,
        updated_at       = now();
END; $$;

-- Reuse pgcrypto for gen_random_uuid() above.
CREATE EXTENSION IF NOT EXISTS pgcrypto;
