#!/bin/bash
# Applies tenant-admin changes (dialplan templates, extensions, DID routing) that custompbx only reads at
# start-up. tenant-admin-api touches /var/lib/pbx-apply/dirty; cron runs this every minute.
# Restart only when no call is active (a restart makes FS directory lookups fail for ~15 s), but never wait
# more than 10 minutes.
M=/var/lib/pbx-apply/dirty
[ -f "$M" ] || exit 0
age=$(( $(date +%s) - $(stat -c %Y "$M") ))
[ "$age" -ge 20 ] || exit 0                       # let several quick edits batch together
calls=$(docker exec freeswitch-host fs_cli -H freeswitch-host -x "show calls count" 2>/dev/null | grep -o '[0-9]* total' | cut -d' ' -f1)
if [ "${calls:-1}" != "0" ] && [ "$age" -lt 600 ]; then exit 0; fi
rm -f "$M"
logger -t pbx-apply-dialplan "restarting custompbx-host (calls=${calls:-?} age=${age}s)"
docker restart custompbx-host >/dev/null 2>&1
