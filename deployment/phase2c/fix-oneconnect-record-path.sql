-- Phase 2k: migrate oneconnect_outbound record_path to tenant_1/<yyyy-mm-dd>/<uuid>.wav
UPDATE dialplan_actions
SET data = 'record_path=/var/lib/freeswitch/recordings/tenant_1/${strftime(%Y-%m-%d)}/${uuid}.wav'
WHERE application = 'set'
  AND data = 'record_path=/var/lib/freeswitch/recordings/${uuid}.wav'
RETURNING id, condition_id, position, data;
