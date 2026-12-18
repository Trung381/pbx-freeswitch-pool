-- Phase 2e — per-tenant trunks, dialplan templates, outbound-prefix policy.
--
-- All new columns carry a DEFAULT so the custompbx-host writer never breaks
-- on a row it did not know about. Nothing in here changes the shape of
-- existing cdr / dialplan / directory rows.

-- ---------- tenant limits + policy ----------------------------------------
ALTER TABLE tenants
    ADD COLUMN IF NOT EXISTS trunks_max                INTEGER     NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS ivr_max                   INTEGER     NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS outbound_policy           VARCHAR(16) NOT NULL DEFAULT 'vn-only'
        CHECK (outbound_policy IN ('vn-only', 'vn+intl', 'custom', 'open')),
    ADD COLUMN IF NOT EXISTS outbound_allow            TEXT[]      NOT NULL DEFAULT ARRAY[]::text[],
    ADD COLUMN IF NOT EXISTS outbound_deny             TEXT[]      NOT NULL DEFAULT ARRAY[]::text[],
    ADD COLUMN IF NOT EXISTS allow_custom_trunk        BOOLEAN     NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS allowed_shared_gateways   TEXT[]      NOT NULL DEFAULT ARRAY[]::text[];

-- Default tenant keeps unlimited behavior and the shared gateways we already
-- have, so nothing current changes.
UPDATE tenants SET outbound_policy = 'open', allow_custom_trunk = true,
                   allowed_shared_gateways = ARRAY['oneconnect','callbot']
WHERE slug = 'default';

-- ---------- tenant trunks -------------------------------------------------
-- A trunk = a pointer to a FS gateway row. We mirror into custompbx's own
-- config_sofia_profile_gateways so sofia status / register still works. The
-- gateway row's param_name is <t<id>_<slug>>, so operator can see at a glance
-- which tenant owns each.
CREATE TABLE IF NOT EXISTS tenant_trunks (
    id              SERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name            VARCHAR(64) NOT NULL,                 -- user-visible label
    gateway_id      INTEGER REFERENCES config_sofia_profile_gateways(id) ON DELETE SET NULL,
    gateway_name    VARCHAR(64),                          -- redundant copy for history
    host            VARCHAR(255) NOT NULL,
    port            INTEGER NOT NULL DEFAULT 5060,
    transport       VARCHAR(8)  NOT NULL DEFAULT 'udp'
        CHECK (transport IN ('udp','tcp','tls')),
    auth_mode       VARCHAR(16) NOT NULL DEFAULT 'register'
        CHECK (auth_mode IN ('register','ip')),
    auth_user       VARCHAR(128),
    -- password is write-only via the API; we never SELECT it back out.
    -- It also lives in config_sofia_profile_gateway_params; the column here
    -- is the canonical copy so an operator can rotate without reading FS.
    auth_pass       VARCHAR(255),
    caller_id       VARCHAR(64),                          -- outbound From user
    enabled         BOOLEAN NOT NULL DEFAULT true,
    notes           VARCHAR(255),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT tenant_trunks_name_unique UNIQUE (tenant_id, name)
);
CREATE INDEX IF NOT EXISTS tenant_trunks_tenant_idx ON tenant_trunks(tenant_id);

-- Outbound routing: a per-tenant ordered list of prefix → trunk rules.
-- Dialplan builds its outbound bridge from the first matching rule.
CREATE TABLE IF NOT EXISTS tenant_outbound_rules (
    id              SERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    position        INTEGER NOT NULL DEFAULT 1,
    pattern         VARCHAR(128) NOT NULL,                -- regex, eg ^0[0-9]{9,10}$
    trunk_id        INTEGER REFERENCES tenant_trunks(id) ON DELETE CASCADE,
    shared_gateway  VARCHAR(64),                          -- or a shared gateway name
    enabled         BOOLEAN NOT NULL DEFAULT true,
    CONSTRAINT tenant_outbound_rules_target_shape
        CHECK ((trunk_id IS NOT NULL AND shared_gateway IS NULL) OR
               (trunk_id IS NULL     AND shared_gateway IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS tenant_outbound_rules_tenant_idx ON tenant_outbound_rules(tenant_id, position);

-- ---------- dialplan templates --------------------------------------------
-- Template-based dialplan the tenant_admin edits through a form. The config
-- jsonb is the source of truth; on each save we regenerate the matching
-- dialplan_extensions / conditions / actions rows. kind picks the generator.
CREATE TABLE IF NOT EXISTS tenant_dialplan_templates (
    id              SERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    kind            VARCHAR(32) NOT NULL
        CHECK (kind IN ('ivr', 'business_hours', 'ring_group', 'did_forward')),
    name            VARCHAR(64) NOT NULL,
    config          JSONB NOT NULL DEFAULT '{}'::jsonb,
    enabled         BOOLEAN NOT NULL DEFAULT true,
    dialplan_ext_id INTEGER REFERENCES dialplan_extensions(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT tenant_templates_name_unique UNIQUE (tenant_id, kind, name)
);
CREATE INDEX IF NOT EXISTS tenant_templates_tenant_idx ON tenant_dialplan_templates(tenant_id);

-- ---------- outbound prefix policy function -------------------------------
-- Returns true iff the tenant may dial this destination. Used by the
-- dialplan guard right next to tenant_can_place_call. Fails OPEN on
-- unknown tenant (default tenant policy = 'open' keeps current behavior).
CREATE OR REPLACE FUNCTION tenant_outbound_allowed(p_tenant_id INTEGER, p_number TEXT)
RETURNS BOOLEAN LANGUAGE plpgsql STABLE AS $$
DECLARE
    v_policy TEXT;
    v_allow  TEXT[];
    v_deny   TEXT[];
    v_pat    TEXT;
BEGIN
    SELECT outbound_policy, outbound_allow, outbound_deny
      INTO v_policy, v_allow, v_deny
      FROM tenants WHERE id = p_tenant_id;
    IF v_policy IS NULL OR v_policy = 'open' THEN
        RETURN TRUE;
    END IF;
    -- Always-deny list: premium / special-service numbers.
    IF v_deny IS NOT NULL THEN
        FOREACH v_pat IN ARRAY v_deny LOOP
            IF p_number ~ v_pat THEN
                RETURN FALSE;
            END IF;
        END LOOP;
    END IF;
    IF v_policy = 'vn-only' THEN
        -- Vietnam domestic: starts with 0 (10-11 digit) or an explicit short code.
        RETURN p_number ~ '^(0[0-9]{8,10}|1[0-9]{3,4})$';
    END IF;
    IF v_policy = 'vn+intl' THEN
        RETURN p_number ~ '^(00[0-9]{6,15}|0[0-9]{8,10}|1[0-9]{3,4})$';
    END IF;
    IF v_policy = 'custom' THEN
        IF v_allow IS NULL OR array_length(v_allow,1) IS NULL THEN
            RETURN FALSE;
        END IF;
        FOREACH v_pat IN ARRAY v_allow LOOP
            IF p_number ~ v_pat THEN
                RETURN TRUE;
            END IF;
        END LOOP;
        RETURN FALSE;
    END IF;
    RETURN TRUE;
END; $$;

-- Add a well-known always-deny preset that every tenant inherits unless the
-- superadmin explicitly overrides outbound_deny. Premium-rate + emergency
-- services are the obvious ones; the operator can extend per-tenant.
UPDATE tenants
   SET outbound_deny = ARRAY['^1900', '^1800', '^113$', '^114$', '^115$']
 WHERE outbound_deny = ARRAY[]::text[] AND slug <> 'default';

-- ---------- extend quota guard dialplan to also carry the prefix check ---
-- We can't amend the existing action ladder from here without hunting the
-- extension row, so we chain a NEW condition on the SAME tenant_quota_guard
-- extension via the cloned update_quota_guard() procedure that runs idem-
-- potently at migration time. If the guard is missing (pre-2c install) we
-- bail quietly.
DO $$
DECLARE
    v_ext INTEGER;
    v_cond INTEGER;
BEGIN
    SELECT id INTO v_ext FROM dialplan_extensions
      WHERE name = 'tenant_quota_guard' LIMIT 1;
    IF v_ext IS NULL THEN RETURN; END IF;
    -- Already extended?
    IF EXISTS (SELECT 1 FROM dialplan_conditions
                WHERE extension_id = v_ext AND field = '${tenant_outbound_ok}') THEN
        RETURN;
    END IF;
    -- Append a resolver action onto the condition that matches every
    -- destination (position 1), then a new condition at position 3 that
    -- rejects when the resolver said no.
    SELECT id INTO v_cond FROM dialplan_conditions
      WHERE extension_id = v_ext AND position = 1 LIMIT 1;
    IF v_cond IS NOT NULL THEN
        INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
        VALUES (3, v_cond, 'set',
                'tenant_outbound_ok=${sql_select SELECT tenant_outbound_allowed(${tenant_id}, ''${destination_number}'')}',
                true)
        ON CONFLICT DO NOTHING;
    END IF;
    INSERT INTO dialplan_conditions (position, extension_id, field, expression, enabled)
    VALUES (3, v_ext, '${tenant_outbound_ok}', '^f$', true)
    RETURNING id INTO v_cond;
    IF v_cond IS NOT NULL THEN
        INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
        VALUES
          (1, v_cond, 'log',   'WARNING tenant ${tenant_id} outbound denied ${destination_number}', true),
          (2, v_cond, 'respond', '503 Destination Not Allowed', true),
          (3, v_cond, 'hangup', 'CALL_REJECTED', true);
    END IF;
END $$;

-- ---------- audit this migration -----------------------------------------
INSERT INTO audit_log (actor_name, actor_role, action, detail)
SELECT 'migration', 'system', 'schema.phase2e',
       jsonb_build_object('note', 'phase2e applied', 'at', now())
WHERE NOT EXISTS (SELECT 1 FROM audit_log WHERE action = 'schema.phase2e');
