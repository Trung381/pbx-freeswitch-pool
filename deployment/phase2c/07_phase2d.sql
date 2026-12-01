-- Phase 2d — admin user mgmt (lockout + audit), extension portal state,
-- end-user portal auth state, supervisor role.
--
-- Backwards compatible: every new column carries a DEFAULT so writers that
-- know only the Phase 2c shape keep working, and nothing here changes a column
-- type on an existing row. The role check on tenant_users is DROP+RECREATE
-- so we can widen it; the old rows still pass.

-- -------------------- tenant_users: lockout + forced password change -------
ALTER TABLE tenant_users
    ADD COLUMN IF NOT EXISTS locked_until          TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS failed_attempts       INTEGER     NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS must_change_password  BOOLEAN     NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS created_by            INTEGER;

-- Widen role to allow 'supervisor' (read-only tenant staff) and 'user'
-- (end-user portal accounts that tenant_admin may create directly in future
-- — today end-users log in through their SIP extension instead).
ALTER TABLE tenant_users DROP CONSTRAINT IF EXISTS tenant_users_role_check;
ALTER TABLE tenant_users ADD  CONSTRAINT tenant_users_role_check
    CHECK (role IN ('superadmin', 'tenant_admin', 'supervisor', 'user'));

ALTER TABLE tenant_users DROP CONSTRAINT IF EXISTS tenant_users_role_shape;
ALTER TABLE tenant_users ADD  CONSTRAINT tenant_users_role_shape CHECK (
    (role = 'superadmin'   AND tenant_id IS NULL)   OR
    (role = 'tenant_admin' AND tenant_id IS NOT NULL) OR
    (role = 'supervisor'   AND tenant_id IS NOT NULL) OR
    (role = 'user'         AND tenant_id IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS tenant_users_locked_idx ON tenant_users(locked_until)
    WHERE locked_until IS NOT NULL;

-- -------------------- audit log -------------------------------------------
CREATE TABLE IF NOT EXISTS audit_log (
    id            BIGSERIAL PRIMARY KEY,
    occurred_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor_user_id INTEGER,                            -- NULL for anonymous (failed login)
    actor_name    VARCHAR(128),
    actor_role    VARCHAR(16),
    tenant_id     INTEGER REFERENCES tenants(id) ON DELETE SET NULL,
    action        VARCHAR(64) NOT NULL,               -- e.g. login.success, user.reset_password
    target_kind   VARCHAR(32),                        -- 'tenant', 'ext', 'user', 'dialplan', 'session'
    target_id     VARCHAR(128),
    remote_addr   VARCHAR(64),
    detail        JSONB       NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX IF NOT EXISTS audit_log_time_idx    ON audit_log(occurred_at DESC);
CREATE INDEX IF NOT EXISTS audit_log_tenant_idx  ON audit_log(tenant_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS audit_log_action_idx  ON audit_log(action, occurred_at DESC);

-- -------------------- extension portal state ------------------------------
-- Portal state for a SIP extension: DND, call-forward, preferred outbound
-- CLI, and lockout for the portal login (which authenticates with the SIP
-- password from directory_domain_user_parameters). Keyed by the directory
-- user id so a tenant_admin deleting the extension cascades the state away.
CREATE TABLE IF NOT EXISTS ext_portal_state (
    ext_id                  INTEGER PRIMARY KEY REFERENCES directory_domain_users(id) ON DELETE CASCADE,
    tenant_id               INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    dnd                     BOOLEAN NOT NULL DEFAULT false,
    cfwd_mode               VARCHAR(16) NOT NULL DEFAULT 'none'
        CHECK (cfwd_mode IN ('none', 'always', 'busy', 'noanswer')),
    cfwd_number             VARCHAR(64),
    preferred_outbound_did  INTEGER REFERENCES tenant_dids(id) ON DELETE SET NULL,
    must_change_password    BOOLEAN NOT NULL DEFAULT false,
    failed_attempts         INTEGER NOT NULL DEFAULT 0,
    locked_until            TIMESTAMPTZ,
    last_login_at           TIMESTAMPTZ,
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS ext_portal_tenant_idx ON ext_portal_state(tenant_id);

-- Seed an ext_portal_state row for every existing directory user so the UI
-- doesn't have to special-case missing rows. Only one row per ext.
INSERT INTO ext_portal_state (ext_id, tenant_id, must_change_password)
SELECT du.id, d.tenant_id,
       COALESCE(dp.value IN ('1234', '0000') OR dp.value = du.name, false)
FROM directory_domain_users du
JOIN directory_domains d       ON d.id = du.parent_id
LEFT JOIN directory_domain_user_parameters dp
       ON dp.parent_id = du.id AND dp.name = 'password'
WHERE NOT EXISTS (SELECT 1 FROM ext_portal_state s WHERE s.ext_id = du.id);

-- -------------------- hangup-cause breakdown material ---------------------
-- tenant_usage_daily already carries totals; add a per-cause breakdown table
-- for the dashboard so the SPA can render hangup-cause bars without scanning
-- cdr on every render. Filled by the same usage_roller goroutine.
CREATE TABLE IF NOT EXISTS tenant_usage_hangup_daily (
    tenant_id    INTEGER     NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    bucket_day   DATE        NOT NULL,
    hangup_cause VARCHAR(64) NOT NULL,
    calls        INTEGER     NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, bucket_day, hangup_cause)
);
CREATE INDEX IF NOT EXISTS tenant_usage_hangup_day_idx ON tenant_usage_hangup_daily(bucket_day DESC);

CREATE OR REPLACE FUNCTION tenant_usage_hangup_rollup(p_tenant_id INTEGER, p_day DATE)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM tenant_usage_hangup_daily
    WHERE tenant_id = p_tenant_id AND bucket_day = p_day;

    INSERT INTO tenant_usage_hangup_daily (tenant_id, bucket_day, hangup_cause, calls)
    SELECT p_tenant_id, p_day, hangup_cause, COUNT(*)
    FROM cdr
    WHERE tenant_id = p_tenant_id
      AND start_stamp >= p_day::timestamptz
      AND start_stamp <  (p_day + INTERVAL '1 day')::timestamptz
    GROUP BY hangup_cause;
END; $$;

-- -------------------- extension helpers -----------------------------------
-- Return (tenant_id, domain_name, ext) for an auth attempt. Used by the
-- portal login, which the caller gives "ext@domain".
CREATE OR REPLACE FUNCTION ext_lookup(p_ext TEXT, p_domain TEXT)
RETURNS TABLE(ext_id INTEGER, tenant_id INTEGER, domain_id INTEGER,
              sip_password TEXT, enabled BOOLEAN)
LANGUAGE sql STABLE AS $$
    SELECT du.id, d.tenant_id, d.id,
           (SELECT dp.value FROM directory_domain_user_parameters dp
             WHERE dp.parent_id = du.id AND dp.name = 'password' LIMIT 1),
           du.enabled
    FROM directory_domain_users du
    JOIN directory_domains d ON d.id = du.parent_id
    WHERE du.name = p_ext AND d.name = p_domain
    LIMIT 1
$$;

-- -------------------- bootstrap audit row ---------------------------------
INSERT INTO audit_log (actor_name, actor_role, action, detail)
SELECT 'migration', 'system', 'schema.phase2d',
       jsonb_build_object('note', 'phase2d applied', 'at', now())
WHERE NOT EXISTS (SELECT 1 FROM audit_log WHERE action = 'schema.phase2d');
