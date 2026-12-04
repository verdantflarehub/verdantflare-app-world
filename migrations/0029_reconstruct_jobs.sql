CREATE TABLE studio.world_reconstruct_jobs (
 job_id text PRIMARY KEY, organization_id text NOT NULL, project_id text NOT NULL,
 route text NOT NULL CHECK (route IN ('route_a','route_b','route_c')),
 input_file_ids text[] NOT NULL CHECK (cardinality(input_file_ids)>0),
 prior_revision_id text NOT NULL, idempotency_key text NOT NULL, input_digest text NOT NULL,
 state text NOT NULL DEFAULT 'queued', stage text NOT NULL DEFAULT 'queued',
 attempt integer NOT NULL DEFAULT 0 CHECK (attempt>=0), lease_id text, generation bigint NOT NULL DEFAULT 0 CHECK (generation>=0),
 result_json jsonb, published_revision_id text, publish_key text, publish_expected text,
 updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(organization_id,project_id,idempotency_key), UNIQUE(organization_id,project_id,publish_key),
 CHECK (state IN ('queued','acquiring','running','validating','succeeded','failed','cancelling','cancelled')),
 CHECK ((state='succeeded')=(result_json IS NOT NULL)),
 CHECK (published_revision_id IS NULL OR state='succeeded')
);
CREATE FUNCTION studio.world_reconstruct_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.state<>OLD.state AND NOT (
 (OLD.state='queued' AND NEW.state IN ('acquiring','cancelling','failed')) OR
 (OLD.state='acquiring' AND NEW.state IN ('running','cancelling','failed')) OR
 (OLD.state='running' AND NEW.state IN ('validating','cancelling','failed')) OR
 (OLD.state='validating' AND NEW.state IN ('succeeded','cancelling','failed')) OR
 (OLD.state='cancelling' AND NEW.state='cancelled')) THEN
 RAISE EXCEPTION 'invalid reconstruction state transition';
 END IF;
 NEW.updated_at=clock_timestamp();
 RETURN NEW;
END $$;
CREATE TRIGGER world_reconstruct_transition BEFORE UPDATE ON studio.world_reconstruct_jobs
FOR EACH ROW EXECUTE FUNCTION studio.world_reconstruct_transition();
CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio.world_reconstruct_jobs FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();
ALTER TABLE studio.world_reconstruct_jobs ENABLE ALWAYS TRIGGER world_handoff_gate;
