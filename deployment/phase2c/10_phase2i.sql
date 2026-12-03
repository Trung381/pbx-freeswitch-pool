-- Phase 2i — SIP TLS + SRTP (opt-in per tenant) and WireGuard VPN peers.
-- Tenants DB: custompbx (postgres-host).

BEGIN;

-- ---------- tenant flags ----------
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS require_tls   BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS vpn_peers_max INT     NOT NULL DEFAULT 0 CHECK (vpn_peers_max >= 0);

-- Default tenant stays wide open (no TLS requirement, no VPN unless superadmin lifts it).
UPDATE tenants SET require_tls=FALSE WHERE slug='default';

-- ---------- vpn_peers ----------
CREATE TABLE IF NOT EXISTS vpn_peers (
    id              SERIAL PRIMARY KEY,
    tenant_id       INT  NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ext_number      TEXT,
    user_id         INT,
    device_name     TEXT NOT NULL,
    public_key      TEXT NOT NULL UNIQUE,
    allowed_ip      INET NOT NULL UNIQUE,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at      TIMESTAMPTZ,
    last_handshake  TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS vpn_peers_tenant_idx ON vpn_peers(tenant_id) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS vpn_peers_ext_idx    ON vpn_peers(tenant_id, ext_number) WHERE revoked_at IS NULL;

-- ---------- vpn_provision_codes (short-lived, single-use) ----------
CREATE TABLE IF NOT EXISTS vpn_provision_codes (
    id              SERIAL PRIMARY KEY,
    tenant_id       INT  NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ext_number      TEXT,
    code_hash       TEXT NOT NULL UNIQUE,
    device_name     TEXT,
    created_by      INT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,
    used_at         TIMESTAMPTZ,
    used_peer_id    INT REFERENCES vpn_peers(id) ON DELETE SET NULL
);
CREATE INDEX IF NOT EXISTS vpn_provision_codes_active_idx
    ON vpn_provision_codes(tenant_id) WHERE used_at IS NULL;

-- ---------- helper: next free IP in 10.99.0.0/24 (skip .1 server, .0, .255) ----------
CREATE OR REPLACE FUNCTION vpn_next_free_ip() RETURNS INET AS $$
DECLARE
    n INT;
BEGIN
    FOR n IN 2..254 LOOP
        IF NOT EXISTS (
            SELECT 1 FROM vpn_peers
            WHERE allowed_ip = ('10.99.0.' || n)::INET
              AND revoked_at IS NULL
        ) THEN
            RETURN ('10.99.0.' || n)::INET;
        END IF;
    END LOOP;
    RAISE EXCEPTION 'vpn subnet full';
END;
$$ LANGUAGE plpgsql;

-- ---------- audit ----------
INSERT INTO audit_log (actor_name, actor_role, action, target_kind, detail)
SELECT 'schema.phase2i', 'system', 'schema.phase2i', 'db',
       jsonb_build_object(
           'added_cols', jsonb_build_array('tenants.require_tls','tenants.vpn_peers_max'),
           'added_tables', jsonb_build_array('vpn_peers','vpn_provision_codes')
       )
WHERE NOT EXISTS (
    SELECT 1 FROM audit_log WHERE action='schema.phase2i'
);

COMMIT;
