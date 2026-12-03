-- Phase 2j — require_tls enforcement + live-call monitoring.

BEGIN;

-- ---------- monitoring flag on tenants ----------
ALTER TABLE tenants
    ADD COLUMN IF NOT EXISTS monitoring_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS monitor_concurrent_max INT NOT NULL DEFAULT 2
        CHECK (monitor_concurrent_max >= 0);

-- Default tenant stays safe.
UPDATE tenants SET monitoring_enabled=FALSE WHERE slug='default';

-- ---------- view for OpenSIPS sql_cacher ----------
-- Keyed by SIP domain name; value = tenant require_tls flag as "t"/"f".
-- Trusted trunks never touch this because they come in on 5080 with
-- a different From domain; the route script checks $si first.
CREATE OR REPLACE VIEW tenant_require_tls_by_domain AS
    SELECT d.name,
           CASE WHEN t.require_tls THEN 't' ELSE 'f' END AS require_tls
    FROM directory_domains d
    JOIN tenants t ON t.id = d.tenant_id;

-- ---------- monitor sessions (audit + concurrency counter) ----------
CREATE TABLE IF NOT EXISTS monitor_sessions (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INT  NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    supervisor_id   INT,
    supervisor_name TEXT NOT NULL,
    supervisor_ext  TEXT,
    target_uuid     TEXT NOT NULL,
    target_ext      TEXT,
    target_direction TEXT,
    mode            TEXT NOT NULL CHECK (mode IN ('listen','whisper','barge','hangup')),
    started_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at        TIMESTAMPTZ,
    remote_addr     INET
);
CREATE INDEX IF NOT EXISTS monitor_sessions_live_idx
    ON monitor_sessions(tenant_id) WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS monitor_sessions_supervisor_live_idx
    ON monitor_sessions(tenant_id, supervisor_id) WHERE ended_at IS NULL;

-- ---------- audit ----------
INSERT INTO audit_log (actor_name, actor_role, action, target_kind, detail)
SELECT 'schema.phase2j', 'system', 'schema.phase2j', 'db',
       jsonb_build_object(
           'added_cols', jsonb_build_array('tenants.monitoring_enabled','tenants.monitor_concurrent_max'),
           'added_views', jsonb_build_array('tenant_require_tls_by_domain'),
           'added_tables', jsonb_build_array('monitor_sessions')
       )
WHERE NOT EXISTS (SELECT 1 FROM audit_log WHERE action='schema.phase2j');

COMMIT;
