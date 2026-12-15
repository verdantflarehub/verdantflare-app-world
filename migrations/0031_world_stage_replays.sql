CREATE TABLE studio.world_stage_replays (
 organization_id text NOT NULL, project_id text NOT NULL,
 replay_job_id text NOT NULL CHECK (replay_job_id ~ '^rpl_[0-9a-f]{32}$'),
 take_id text NOT NULL,
 idempotency_key text NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 256),
 request_digest text NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
 look_reproducibility text NOT NULL CHECK (look_reproducibility IN ('l2_raw_cycles','l2_cycles_plus_dlss5')),
 quality_profile text NOT NULL CHECK (quality_profile='master'),
 plan jsonb NOT NULL,
 state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','leasing','rendering','enhancing','publishing','done','failed')),
 runtime_slot text NOT NULL,
 lease_id text, fencing_token bigint, pod_uid text, container_id text, boot_id text,
 progress jsonb NOT NULL DEFAULT '{}'::jsonb,
 receipt jsonb, outputs jsonb,
 failure_reason text,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
 PRIMARY KEY (organization_id,project_id,replay_job_id),
 UNIQUE (replay_job_id),
 UNIQUE (organization_id,project_id,idempotency_key),
 FOREIGN KEY (organization_id,project_id,take_id) REFERENCES studio.world_stage_takes(organization_id,project_id,take_id) ON DELETE RESTRICT,
 CHECK ((state IN ('done','failed'))=(finished_at IS NOT NULL)),
 CHECK (state<>'done' OR (outputs IS NOT NULL AND receipt IS NOT NULL)),
 CHECK (state<>'failed' OR failure_reason IS NOT NULL)
);
CREATE INDEX world_stage_replays_pending ON studio.world_stage_replays (runtime_slot, created_at) WHERE state NOT IN ('done','failed');
CREATE FUNCTION studio.world_stage_replay_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'queued' OR NEW.lease_id IS NOT NULL OR NEW.receipt IS NOT NULL OR NEW.outputs IS NOT NULL THEN
   RAISE EXCEPTION 'stage replay must start queued without a lease' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM studio.world_stage_takes t WHERE t.organization_id=NEW.organization_id AND t.project_id=NEW.project_id
                 AND t.take_id=NEW.take_id AND t.state='sealed' AND t.look_reproducibility=NEW.look_reproducibility) THEN
   RAISE EXCEPTION 'stage replay needs a sealed take with the same look' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
 END IF;
 IF TG_OP='DELETE' THEN
  IF OLD.state NOT IN ('done','failed') THEN
   RAISE EXCEPTION 'active stage replay cannot be deleted' USING ERRCODE='23514';
  END IF;
  RETURN OLD;
 END IF;
 IF OLD.state IN ('done','failed') THEN
  RAISE EXCEPTION 'finished stage replay is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.organization_id<>OLD.organization_id OR NEW.project_id<>OLD.project_id OR NEW.replay_job_id<>OLD.replay_job_id
  OR NEW.take_id<>OLD.take_id OR NEW.idempotency_key<>OLD.idempotency_key OR NEW.request_digest<>OLD.request_digest
  OR NEW.look_reproducibility<>OLD.look_reproducibility OR NEW.quality_profile<>OLD.quality_profile OR NEW.plan<>OLD.plan
  OR NEW.runtime_slot<>OLD.runtime_slot OR NEW.created_at<>OLD.created_at THEN
  RAISE EXCEPTION 'stage replay request is immutable' USING ERRCODE='23514';
 END IF;
 -- A bound target is write-once: the lease's pod/container/boot never change once recorded.
 IF (OLD.pod_uid IS NOT NULL AND NEW.pod_uid IS DISTINCT FROM OLD.pod_uid)
  OR (OLD.container_id IS NOT NULL AND NEW.container_id IS DISTINCT FROM OLD.container_id)
  OR (OLD.boot_id IS NOT NULL AND NEW.boot_id IS DISTINCT FROM OLD.boot_id) THEN
  RAISE EXCEPTION 'stage replay target is write-once' USING ERRCODE='23514';
 END IF;
 IF NOT ((OLD.state=NEW.state)
  OR (OLD.state='queued' AND NEW.state IN ('leasing','failed'))
  OR (OLD.state='leasing' AND NEW.state IN ('queued','rendering','failed'))
  OR (OLD.state='rendering' AND NEW.state IN ('enhancing','publishing','failed'))
  OR (OLD.state='enhancing' AND NEW.state IN ('publishing','failed'))
  OR (OLD.state='publishing' AND NEW.state IN ('done','failed'))) THEN
  RAISE EXCEPTION 'invalid stage replay transition' USING ERRCODE='23514';
 END IF;
 IF NEW.state='enhancing' AND NEW.look_reproducibility<>'l2_cycles_plus_dlss5' THEN
  RAISE EXCEPTION 'raw replay never runs the enhancer' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER world_stage_replay_guard BEFORE INSERT OR UPDATE OR DELETE ON studio.world_stage_replays
FOR EACH ROW EXECUTE FUNCTION studio.world_stage_replay_guard();
CREATE TRIGGER world_stage_truncate_guard BEFORE TRUNCATE ON studio.world_stage_replays FOR EACH STATEMENT EXECUTE FUNCTION studio.world_stage_truncate_guard();
CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio.world_stage_replays FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();
ALTER TABLE studio.world_stage_replays ENABLE ALWAYS TRIGGER world_handoff_gate;
