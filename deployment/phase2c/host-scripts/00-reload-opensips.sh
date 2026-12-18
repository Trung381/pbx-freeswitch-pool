#!/bin/bash
# Phase 2i. Reload OpenSIPS after Lets Encrypt renews td1.tekomi.vn.
# tls_mgm is configured in script mode (no DB) so there is no live tls_reload;
# a container restart is cheap (<3s) and the only reliable path.
set -e
if [ "${RENEWED_LINEAGE}" = "/etc/letsencrypt/live/td1.tekomi.vn" ]; then
    docker restart opensips-host >/dev/null 2>&1 || true
    logger "pbx: opensips-host restarted for LE cert renewal of td1.tekomi.vn"
fi
