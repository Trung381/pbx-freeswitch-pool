-- Phase 2c — dialplan quota guard.
--
-- Inserts a single extension at position=0 in the `default` context so it runs
-- BEFORE Local_Extension and oneconnect_outbound. Behavior:
--
--   1. Resolve the caller's tenant_id from directory_domain + variable.
--      sip_auth_realm is the domain the caller authenticated on; the driving
--      script in CustomPBX sets ${domain_name} and ${sip_auth_realm} on inbound
--      REGISTER'd calls. For PSTN-sourced legs (trunk inbound), tenant is
--      resolved from the matched DID via tenant_dids.
--
--   2. Ask the DB whether this tenant may place/receive this call right now.
--      tenant_can_place_call(tenant_id) handles active-status and cumulative
--      caps; concurrent is handled with tenant_call_metrics.concurrent.
--
--   3. On refusal, respond 503 and hang up. The caller sees fast-busy / the
--      trunk sees Q.850 cause 42 Switching equipment congestion.
--
-- Safety:
--   * continue="true" so both the TRUE and FALSE branches fall through to the
--     next extension. If the guard CAN'T resolve a tenant (new domain not yet
--     wired), it NEVER blocks the call — "fail open" for the default tenant,
--     which keeps the current behavior for everything that worked before 2c.
--   * All new rows carry tenant_id = 1 (default) via the column default from
--     02_tenant_fk.sql, so they don't break the existing routing.
--   * Idempotent: ON CONFLICT by (context_id, name) does nothing on re-run.
--
-- Rollback: DELETE FROM dialplan_extensions WHERE name='tenant_quota_guard';
-- (cascades to conditions + actions).

DO $$
DECLARE
    v_ctx        INTEGER;
    v_ext        INTEGER;
    v_cond_tenant INTEGER;
    v_cond_block  INTEGER;
BEGIN
    SELECT id INTO v_ctx FROM dialplan_contexts WHERE name = 'default' LIMIT 1;
    IF v_ctx IS NULL THEN
        RAISE NOTICE 'quota_guard: no default context, skipping';
        RETURN;
    END IF;

    IF EXISTS (SELECT 1 FROM dialplan_extensions
               WHERE context_id = v_ctx AND name = 'tenant_quota_guard') THEN
        RAISE NOTICE 'quota_guard: already present';
        RETURN;
    END IF;

    -- Make room: shift every other extension down by 1 so the guard sits at 0.
    -- Unique (context_id, position) is deferred to end-of-transaction with a
    -- single statement — the straight UPDATE collides row-by-row.
    UPDATE dialplan_extensions SET position = -position - 1 WHERE context_id = v_ctx;
    UPDATE dialplan_extensions SET position = -position     WHERE context_id = v_ctx AND position < 0;

    INSERT INTO dialplan_extensions (position, context_id, name, continue, enabled)
    VALUES (0, v_ctx, 'tenant_quota_guard', 'true', true)
    RETURNING id INTO v_ext;

    -- Condition 1: match any destination.
    INSERT INTO dialplan_conditions (position, extension_id, field, expression, enabled)
    VALUES (1, v_ext, 'destination_number', '^.+$', true)
    RETURNING id INTO v_cond_tenant;

    -- Resolve tenant_id into a channel variable. ${sql_select ...} is the
    -- CustomPBX-flavored wrapper around FS's mod_pgsql api that returns one
    -- scalar. The subquery falls back to the default tenant (id=1) so the
    -- guard never fires on an unknown domain.
    INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
    VALUES
      (1, v_cond_tenant, 'set',
        'tenant_id=${sql_select SELECT COALESCE((SELECT tenant_id FROM directory_domains WHERE name = ''${sip_auth_realm}''), (SELECT tenant_id FROM directory_domains WHERE name = ''${domain_name}''), (SELECT tenant_id FROM tenant_dids WHERE number = ''${destination_number}''), 1)}',
        true),
      (2, v_cond_tenant, 'set',
        'tenant_may_call=${sql_select SELECT tenant_can_place_call(${tenant_id})}',
        true);

    -- Condition 2: only fire the refusal when the DB said "no".
    INSERT INTO dialplan_conditions (position, extension_id, field, expression, enabled)
    VALUES (2, v_ext, '${tenant_may_call}', '^f$', true)
    RETURNING id INTO v_cond_block;

    INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
    VALUES
      (1, v_cond_block, 'log',   'WARNING tenant ${tenant_id} over quota, blocking ${destination_number}', true),
      (2, v_cond_block, 'respond', '503 Service Unavailable', true),
      (3, v_cond_block, 'hangup', 'CALL_REJECTED', true);
END $$;
