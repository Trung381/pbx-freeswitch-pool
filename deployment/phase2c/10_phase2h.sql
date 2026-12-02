-- Phase 2h — per-tenant call recordings + quota + retention + CDR retention.
--
-- New columns default so phase 2g rows keep working.
-- Default tenant (slug='default') stays unlimited.

ALTER TABLE tenants
    ADD COLUMN IF NOT EXISTS recording_enabled      BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN IF NOT EXISTS recording_quota_bytes  BIGINT  NOT NULL DEFAULT 1073741824,          -- 1 GiB
    ADD COLUMN IF NOT EXISTS recording_retention_days INTEGER NOT NULL DEFAULT 30,                -- 0 = forever
    ADD COLUMN IF NOT EXISTS cdr_retention_days     INTEGER NOT NULL DEFAULT 180,                 -- 0 = forever
    ADD COLUMN IF NOT EXISTS recording_overflow     VARCHAR(10) NOT NULL DEFAULT 'stop'
        CHECK (recording_overflow IN ('stop', 'rotate'));

-- Default tenant: unlimited quota, keep forever.
UPDATE tenants
   SET recording_quota_bytes = 0,
       recording_retention_days = 0,
       cdr_retention_days = 0
 WHERE slug = 'default';

-- Index of every known recording file, keyed by tenant for RBAC and quota.
CREATE TABLE IF NOT EXISTS tenant_recordings (
    id           SERIAL PRIMARY KEY,
    tenant_id    INTEGER     NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    call_uuid    UUID,
    ext_number   VARCHAR(32),             -- best-effort: the recorded extension (callee for inbound, caller for outbound)
    caller_num   VARCHAR(64),
    dest_num     VARCHAR(64),
    direction    VARCHAR(16),
    duration_s   INTEGER,
    bytes        BIGINT      NOT NULL DEFAULT 0,
    -- relative to MEDIA_ROOT, e.g. "tenant_3/2026-12-02/<uuid>.wav"
    rel_path     TEXT        NOT NULL,
    recorded_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at   TIMESTAMPTZ,
    CONSTRAINT tenant_recordings_rel_path_unique UNIQUE (rel_path)
);
CREATE INDEX IF NOT EXISTS tenant_recordings_tenant_time_idx
    ON tenant_recordings(tenant_id, recorded_at DESC)
    WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS tenant_recordings_ext_idx
    ON tenant_recordings(tenant_id, ext_number)
    WHERE deleted_at IS NULL;

-- Serializes the nightly cleanup job across replicas (future-proof).
CREATE TABLE IF NOT EXISTS tenant_recording_job_lock (
    id            INTEGER PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    started_at    TIMESTAMPTZ,
    finished_at   TIMESTAMPTZ,
    last_summary  JSONB
);
INSERT INTO tenant_recording_job_lock (id) VALUES (1) ON CONFLICT DO NOTHING;

-- SQL fn exposed via mod_cdr_pg / future dialplan guard. Right now the Go
-- layer is the source of truth on the flip; this lets admins verify what
-- the dialplan would see:
--   SELECT tenant_recording_allowed(3);
CREATE OR REPLACE FUNCTION tenant_recording_allowed(p_tenant_id INT) RETURNS BOOLEAN AS $$
DECLARE
    v_enabled BOOLEAN;
    v_quota   BIGINT;
    v_over    VARCHAR(10);
    v_used    BIGINT;
BEGIN
    SELECT recording_enabled, recording_quota_bytes, recording_overflow
      INTO v_enabled, v_quota, v_over
      FROM tenants WHERE id = p_tenant_id;
    IF NOT FOUND OR NOT v_enabled THEN
        RETURN false;
    END IF;
    IF v_quota = 0 OR v_over = 'rotate' THEN
        RETURN true;
    END IF;
    SELECT COALESCE(SUM(bytes), 0) INTO v_used
      FROM tenant_recordings
     WHERE tenant_id = p_tenant_id AND deleted_at IS NULL;
    RETURN v_used < v_quota;
END;
$$ LANGUAGE plpgsql STABLE;

INSERT INTO audit_log (actor_name, actor_role, action, detail)
SELECT 'migration', 'system', 'schema.phase2h',
       jsonb_build_object('note', 'phase2h applied', 'at', now())
WHERE NOT EXISTS (SELECT 1 FROM audit_log WHERE action = 'schema.phase2h');
