-- New admissions have no cap. Existing frozen requests keep their original
-- identity, including any historical amount. Do not release stopped work.
CREATE OR REPLACE FUNCTION studio.world_analysis_request_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'pending' OR NEW.lease_id IS NOT NULL OR NEW.error_code<>'' THEN RAISE EXCEPTION 'invalid admission'; END IF;
  RETURN NEW;
 END IF;
 IF TG_OP<>'UPDATE' THEN RAISE EXCEPTION 'immutable analysis request'; END IF;
 IF (NEW.organization_id,NEW.owner_id,NEW.task_id,NEW.draft_id,NEW.revision_id,NEW.file_id,NEW.source_sha256,NEW.request_sha256,NEW.request,NEW.created_at,NEW.pipeline_version) IS DISTINCT FROM
    (OLD.organization_id,OLD.owner_id,OLD.task_id,OLD.draft_id,OLD.revision_id,OLD.file_id,OLD.source_sha256,OLD.request_sha256,OLD.request,OLD.created_at,OLD.pipeline_version) THEN RAISE EXCEPTION 'immutable analysis request'; END IF;
 IF NEW.state IS DISTINCT FROM OLD.state AND NOT ((OLD.state='pending' AND NEW.state='preparing') OR (OLD.state='preparing' AND NEW.state IN ('queued','failed'))) THEN RAISE EXCEPTION 'invalid admission transition'; END IF;
 IF NEW.state='queued' AND NOT EXISTS(SELECT 1 FROM studio.world_analysis_tasks t WHERE t.organization_id=NEW.organization_id AND t.owner_id=NEW.owner_id AND t.task_id=NEW.task_id AND t.pipeline_version=NEW.pipeline_version AND t.save_learning AND t.include_typed_results AND t.total_budget=COALESCE(NEW.request->>'budget_limit','')) THEN RAISE EXCEPTION 'admission requires complete task'; END IF;
 RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION studio.world_analysis_prompt_diagnostic_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior record; receipt jsonb; diagnostic text;
BEGIN
 diagnostic := NEW.request->'retry'->>'diagnostic';
 IF NEW.attempt<>3 AND diagnostic IS NULL THEN RETURN NEW; END IF;
 SELECT * INTO prior FROM studio.world_analysis_current_prompts WHERE organization_id=NEW.organization_id AND owner_id=NEW.owner_id AND task_id=NEW.task_id AND batch_key=NEW.batch_key;
 receipt := NEW.request->'retry'->'failure_receipt';
 IF prior.state IS DISTINCT FROM 'failed'
 OR (NEW.attempt=3 AND prior.request->'retry'->>'number' IS DISTINCT FROM '2')
 OR receipt->>'call_id' IS DISTINCT FROM prior.call_id::text
 OR receipt->>'task_id' IS DISTINCT FROM NEW.task_id::text
 OR receipt->>'model_id' IS DISTINCT FROM NEW.request->>'model_id'
 OR receipt->'analysis'->>'finish_reason' IS DISTINCT FROM 'STOP'
 OR receipt->'analysis'->'input'->>'source_text_sha256' IS DISTINCT FROM NEW.request->>'source_text_sha256'
 OR (prior.native_result IS NOT NULL AND prior.native_result IS DISTINCT FROM receipt
     AND NOT COALESCE((
       -- A failed terminal summary omits the analysis and redacts settlement.
       -- Only a matching summary may be expanded from the original channel.
       diagnostic='prompt-empty-negative-v1' AND NEW.attempt=3
       AND NOT (prior.native_result ? 'analysis')
       AND prior.native_result->>'reason_code' IN ('unknown','output_schema_mismatch')
       AND prior.native_result @> '{"schema_version":1,"media":"analysis","operation":"analyze","state":"failed"}'
       AND receipt @> (prior.native_result - 'settlement' - 'reason_code')
     ),false)) THEN
  RAISE EXCEPTION 'prompt diagnostic requires bound complete native receipt';
 END IF;
 IF diagnostic='prompt-empty-negative-v1' AND NEW.attempt=3 THEN
  IF prior.error_code IS DISTINCT FROM 'native_failed' OR receipt->>'state' IS DISTINCT FROM 'failed'
  OR receipt->>'reason_code' IS DISTINCT FROM 'output_schema_mismatch'
  OR receipt->'analysis'->'response_schema_verified' IS DISTINCT FROM 'false'::jsonb THEN RAISE EXCEPTION 'prompt schema diagnostic mismatch'; END IF;
 ELSIF diagnostic='prompt-evidence-v1' THEN
  IF prior.error_code IS DISTINCT FROM 'prompt_invalid' OR prior.native_result IS DISTINCT FROM receipt
  OR receipt->>'state' IS DISTINCT FROM 'completed'
  OR receipt->'analysis'->'response_schema_verified' IS DISTINCT FROM 'true'::jsonb THEN RAISE EXCEPTION 'prompt evidence diagnostic mismatch'; END IF;
 ELSE RAISE EXCEPTION 'unsupported prompt diagnostic';
 END IF;
 RETURN NEW;
END; $$;
