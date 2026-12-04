#!/bin/bash
# Phase 2m test teardown: stop the local test instance, drop the test DB,
# remove the creds file. Safe to re-run.
set -e
docker rm -f tenant-admin-api-test >/dev/null 2>&1 || true
docker exec postgres-host psql -U custompbx -d postgres \
  -c "DROP DATABASE IF EXISTS custompbx_uitest" >/dev/null 2>&1 || true
rm -f /root/pbx-uitest-creds.env /tmp/uitest-sa.cookie
rm -rf /tmp/pbx-uitest-fs-root /tmp/pbx-uitest-media
echo "teardown complete"
