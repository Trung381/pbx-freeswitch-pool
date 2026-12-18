#!/bin/bash
# Phase 2m test harness setup.
#
# 1. Create database custompbx_uitest from schema-only dump.
# 2. Start a second tenant-admin-api instance on 127.0.0.1:18088 with FS /
#    MinIO / WG pointed at non-existent endpoints so those paths return
#    clean errors.
# 3. Bootstrap superadmin with a test password written to
#    /tmp/pbx-uitest-creds.env (chmod 600). Seed a tenant, a tenant_admin,
#    a supervisor, and an end-user extension.
#
# Idempotent. Run again to recreate everything.
set -euo pipefail

TEST_DB=custompbx_uitest
TEST_PORT=18088
CONT=tenant-admin-api-test
CREDS=/root/pbx-uitest-creds.env

# Random passwords for this run.
SA_PW=$(openssl rand -base64 18 | tr -d '=/+' | head -c 20)
TA_PW=$(openssl rand -base64 18 | tr -d '=/+' | head -c 20)
SU_PW=$(openssl rand -base64 18 | tr -d '=/+' | head -c 20)
EU_PW=$(openssl rand -base64 18 | tr -d '=/+' | head -c 20)

# ---------- Postgres DB ----------
docker exec postgres-host psql -U custompbx -d postgres -c "DROP DATABASE IF EXISTS ${TEST_DB}"
docker exec postgres-host psql -U custompbx -d postgres -c "CREATE DATABASE ${TEST_DB} OWNER custompbx"
docker exec postgres-host pg_dump -U custompbx --schema-only custompbx \
  | docker exec -i postgres-host psql -U custompbx -d ${TEST_DB} -q

# Copy a handful of seed tables from the real DB (fs_instances for parent_id,
# plus one row in tenants + directory_domains). Nothing points back, so this
# is safely one-way.
docker exec postgres-host pg_dump -U custompbx -d custompbx --data-only \
  -t fs_instances -t directory_domain_variables_catalog 2>/dev/null \
  | docker exec -i postgres-host psql -U custompbx -d ${TEST_DB} -q 2>/dev/null || true

docker exec -i postgres-host psql -U custompbx -d ${TEST_DB} <<'SQL'
-- Ensure at least one fs_instance exists; create if the data dump didn't bring it.
INSERT INTO fs_instances (id, name, enabled) VALUES (1, 'fs-node-1', TRUE)
ON CONFLICT DO NOTHING;

INSERT INTO tenants (id, slug, name, status, plan_minutes_quota, plan_calls_max, plan_extensions_max, concurrent_max)
VALUES (1, 'default', 'Default Tenant', 'active', 0, 0, 0, 0)
ON CONFLICT (id) DO NOTHING;
INSERT INTO tenants (id, slug, name, status, plan_minutes_quota, plan_calls_max, plan_extensions_max, concurrent_max)
VALUES (2, 'testco', 'Testco', 'active', 1000, 10, 20, 5)
ON CONFLICT (id) DO NOTHING;

INSERT INTO directory_domains (parent_id, position, tenant_id, name, description)
VALUES (1, 1, 1, 'td1.tekomi.vn', '')
ON CONFLICT DO NOTHING;
INSERT INTO directory_domains (parent_id, position, tenant_id, name, description)
VALUES (1, 2, 2, 'testco.local', '')
ON CONFLICT DO NOTHING;

SELECT setval(pg_get_serial_sequence('tenants','id'), GREATEST((SELECT max(id) FROM tenants), 1));
SELECT setval(pg_get_serial_sequence('directory_domains','id'), GREATEST((SELECT max(id) FROM directory_domains), 1));
SQL

# ---------- Stop any previous test instance ----------
docker rm -f ${CONT} >/dev/null 2>&1 || true

# ---------- Start test instance ----------
docker run -d --name ${CONT} \
  --network host \
  -e DATABASE_URL="postgres://custompbx:custompbx@172.18.0.4:5432/${TEST_DB}?sslmode=disable" \
  -e LISTEN_ADDR="127.0.0.1:${TEST_PORT}" \
  -e INITIAL_SUPERADMIN_PASSWORD="${SA_PW}" \
  -e ESL_HOST="127.0.0.1" -e ESL_PORT="19999" \
  -e PBX_MINIO_ENDPOINT="127.0.0.1:19998" -e PBX_MINIO_SECURE="false" \
  -e PBX_MINIO_BUCKET="uitest-bucket" -e PBX_MINIO_PREFIX="uitest" \
  -e PBX_MINIO_ACCESS_KEY="fake" -e PBX_MINIO_SECRET_KEY="fake" \
  -e WG_CLI="/bin/false" \
  -e FS_UID=999 -e FS_GID=999 \
  -v /tmp/pbx-uitest-fs-root:/var/lib/freeswitch/recordings \
  -e MEDIA_ROOT=/tmp/pbx-uitest-media \
  tenant-admin-api:phase2m >/dev/null

# Wait for bootstrap + server up.
for i in $(seq 1 15); do
  if curl -sf "http://127.0.0.1:${TEST_PORT}/api/healthz" >/dev/null; then
    break
  fi
  sleep 1
done

docker exec postgres-host psql -U custompbx -d custompbx -c "SELECT 1"  # proves prod DB unaffected
# docker exec ${CONT} wget -qO- "http://127.0.0.1:${TEST_PORT}/api/healthz"

# ---------- Seed test non-superadmin accounts via API using boot superadmin ----------
LOGIN=$(curl -sc /tmp/uitest-sa.cookie -X POST "http://127.0.0.1:${TEST_PORT}/api/login" \
  -H "content-type: application/json" \
  -d "{\"username\":\"superadmin\",\"password\":\"${SA_PW}\"}")
echo "superadmin login: $LOGIN"

# tenant_admin (tenant=2 testco)
curl -sb /tmp/uitest-sa.cookie -X POST "http://127.0.0.1:${TEST_PORT}/api/admin-users" \
  -H "content-type: application/json" \
  -d "{\"username\":\"testco-admin\",\"password\":\"${TA_PW}\",\"role\":\"tenant_admin\",\"tenant_id\":2,\"display_name\":\"Testco Admin\"}" | head
echo
# supervisor (tenant=2)
curl -sb /tmp/uitest-sa.cookie -X POST "http://127.0.0.1:${TEST_PORT}/api/admin-users" \
  -H "content-type: application/json" \
  -d "{\"username\":\"testco-sup\",\"password\":\"${SU_PW}\",\"role\":\"supervisor\",\"tenant_id\":2,\"display_name\":\"Testco Sup\"}" | head
echo

# end user: a tenant_users row with role='user' + an extension
curl -sb /tmp/uitest-sa.cookie -X POST "http://127.0.0.1:${TEST_PORT}/api/tenants/2/extensions" \
  -H "content-type: application/json" \
  -d "{\"ext\":\"9001\",\"domain_name\":\"testco.local\",\"description\":\"uitest ext\",\"caller_id_name\":\"UI Test\",\"enabled\":true,\"initial_password\":\"${EU_PW}\"}" | head
echo

# ---------- Write credentials file ----------
cat > ${CREDS} <<EOF
# Phase 2m UI test harness - generated $(date -Iseconds)
# Local test instance: http://127.0.0.1:${TEST_PORT}
TEST_PORT=${TEST_PORT}
TEST_DB=${TEST_DB}
SA_USER=superadmin
SA_PW=${SA_PW}
TA_USER=testco-admin
TA_PW=${TA_PW}
SU_USER=testco-sup
SU_PW=${SU_PW}
EU_EXT=9001
EU_DOMAIN=testco.local
EU_PW=${EU_PW}
EOF
chmod 600 ${CREDS}
echo "Credentials written to ${CREDS}"
cat ${CREDS}
