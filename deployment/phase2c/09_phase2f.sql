-- Phase 2f — media library (IVR greetings) + trunk live-status is
-- resolved from FS ESL at request time, no schema needed for that.
--
-- All new columns carry DEFAULT so phase2e writers never break.

ALTER TABLE tenants
    ADD COLUMN IF NOT EXISTS media_quota_bytes BIGINT NOT NULL DEFAULT 52428800; -- 50 MiB

-- Default tenant unlimited.
UPDATE tenants SET media_quota_bytes = 0 WHERE slug = 'default';

CREATE TABLE IF NOT EXISTS tenant_media (
    id                SERIAL PRIMARY KEY,
    tenant_id         INTEGER     NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    -- Server-generated name; original_name kept for display only.
    filename          VARCHAR(128) NOT NULL,
    original_name     VARCHAR(255),
    mime              VARCHAR(64)  NOT NULL DEFAULT 'audio/wav',
    kind              VARCHAR(16)  NOT NULL DEFAULT 'wav'
        CHECK (kind IN ('wav', 'mp3')),
    size_bytes        BIGINT       NOT NULL,
    duration_ms       INTEGER,
    sample_rate       INTEGER,
    channels          SMALLINT,
    bits_per_sample   SMALLINT,
    uploaded_by       INTEGER,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    CONSTRAINT tenant_media_tenant_fname_unique UNIQUE (tenant_id, filename)
);
CREATE INDEX IF NOT EXISTS tenant_media_tenant_idx ON tenant_media(tenant_id, created_at DESC);

INSERT INTO audit_log (actor_name, actor_role, action, detail)
SELECT 'migration', 'system', 'schema.phase2f',
       jsonb_build_object('note', 'phase2f applied', 'at', now())
WHERE NOT EXISTS (SELECT 1 FROM audit_log WHERE action = 'schema.phase2f');
