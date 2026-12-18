-- Phase 2q: allow the timed_ring dialplan template kind.
ALTER TABLE tenant_dialplan_templates DROP CONSTRAINT IF EXISTS tenant_dialplan_templates_kind_check;
ALTER TABLE tenant_dialplan_templates ADD CONSTRAINT tenant_dialplan_templates_kind_check
  CHECK (kind IN ($$did_forward$$, $$ring_group$$, $$business_hours$$, $$ivr$$, $$timed_ring$$));
