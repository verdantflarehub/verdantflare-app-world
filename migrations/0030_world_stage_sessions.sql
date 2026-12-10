CREATE TABLE studio.world_stage_runtime_slots (
 slot_id text PRIMARY KEY CHECK (slot_id ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
 holder_organization_id text, holder_project_id text, holder_session_id text,
 generation bigint NOT NULL DEFAULT 0 CHECK (generation>=0),
 updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK ((holder_session_id IS NULL)=(holder_organization_id IS NULL) AND (holder_session_id IS NULL)=(holder_project_id IS NULL))
);
CREATE TABLE studio.world_stage_sessions (
 organization_id text NOT NULL CHECK (length(organization_id) BETWEEN 1 AND 128),
 project_id text NOT NULL CHECK (length(project_id) BETWEEN 1 AND 128),
 session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
 set_revision_id text NOT NULL CHECK (length(set_revision_id) BETWEEN 1 AND 128),
 idempotency_key text NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 256),
 input_digest text NOT NULL CHECK (input_digest ~ '^[0-9a-f]{64}$'),
 requested_by text NOT NULL CHECK (length(requested_by) BETWEEN 1 AND 128),
 runtime_slot text NOT NULL REFERENCES studio.world_stage_runtime_slots(slot_id) ON DELETE RESTRICT,
 state text NOT NULL DEFAULT 'queued',
 generation bigint NOT NULL DEFAULT 1 CHECK (generation>=1),
 run_nonce text NOT NULL CHECK (length(run_nonce) BETWEEN 16 AND 128),
 resources_allocated boolean NOT NULL DEFAULT false,
 never_allocated boolean NOT NULL DEFAULT false,
 lease_id text, fencing_token bigint CHECK (fencing_token IS NULL OR fencing_token>0),
 lease_version bigint CHECK (lease_version IS NULL OR lease_version>=0),
 lease_state text, gpu_uuids text[] NOT NULL DEFAULT '{}',
 lease_granted_at timestamptz, bound_at timestamptz,
 pod_uid text, container_id text, boot_id text,
 command_seq bigint NOT NULL DEFAULT 0 CHECK (command_seq>=0),
 enhancer_revision bigint NOT NULL DEFAULT 0 CHECK (enhancer_revision>=0),
 seat_generation bigint NOT NULL DEFAULT 1 CHECK (seat_generation>=1),
 idle_timeout_sec integer NOT NULL DEFAULT 300 CHECK (idle_timeout_sec BETWEEN 1 AND 86400),
 last_activity_at timestamptz NOT NULL DEFAULT now(),
 sealing_reason text, sealing_started_at timestamptz, failure_reason text,
 cleanup_receipt jsonb,
 control jsonb NOT NULL DEFAULT '{}'::jsonb,
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (organization_id,project_id,session_id),
 UNIQUE (session_id),
 UNIQUE (organization_id,project_id,idempotency_key),
 CHECK (state IN ('queued','cooking','acquiring','streaming','sealing','closed','failed')),
 CHECK (NOT (never_allocated AND resources_allocated)),
 CHECK (state NOT IN ('closed','failed') OR cleanup_receipt IS NOT NULL OR never_allocated),
 CHECK (state<>'sealing' OR (sealing_started_at IS NOT NULL AND sealing_reason IS NOT NULL)),
 CHECK (state NOT IN ('acquiring','streaming') OR resources_allocated),
 CHECK (state<>'streaming' OR (lease_id IS NOT NULL AND fencing_token IS NOT NULL AND bound_at IS NOT NULL AND pod_uid IS NOT NULL AND container_id IS NOT NULL AND boot_id IS NOT NULL AND cardinality(gpu_uuids)>0))
);
CREATE UNIQUE INDEX world_stage_sessions_one_active_per_slot ON studio.world_stage_sessions(runtime_slot) WHERE state NOT IN ('closed','failed');
CREATE TABLE studio.world_stage_commands (
 organization_id text NOT NULL, project_id text NOT NULL, session_id text NOT NULL,
 command_seq bigint NOT NULL CHECK (command_seq>0),
 generation bigint NOT NULL CHECK (generation>=1),
 kind text NOT NULL CHECK (kind IN ('control_light','sequence_lights','set_camera','enhancer_set','enhancer_fallback','enhancer_recover','seat_transfer')),
 idempotency_key text CHECK (idempotency_key IS NULL OR length(idempotency_key) BETWEEN 1 AND 256),
 request_digest text NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
 payload jsonb NOT NULL,
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','applied','rejected','superseded')),
 applied_frame_id bigint CHECK (applied_frame_id IS NULL OR applied_frame_id>=0),
 applied_payload jsonb, history_reset boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(), applied_at timestamptz,
 PRIMARY KEY (organization_id,project_id,session_id,command_seq),
 UNIQUE (organization_id,project_id,session_id,kind,idempotency_key),
 FOREIGN KEY (organization_id,project_id,session_id) REFERENCES studio.world_stage_sessions(organization_id,project_id,session_id) ON DELETE RESTRICT,
 CHECK ((status='applied')=(applied_frame_id IS NOT NULL AND applied_at IS NOT NULL))
);
CREATE TABLE studio.world_stage_takes (
 organization_id text NOT NULL, project_id text NOT NULL, session_id text NOT NULL,
 take_id text NOT NULL CHECK (length(take_id) BETWEEN 1 AND 128),
 idempotency_key text NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 256),
 request_digest text NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
 name text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
 state text NOT NULL DEFAULT 'sealing' CHECK (state IN ('sealing','sealed','failed')),
 start_frame bigint NOT NULL CHECK (start_frame>=0), end_frame bigint NOT NULL,
 look_reproducibility text NOT NULL CHECK (look_reproducibility IN ('l2_raw_cycles','l2_cycles_plus_dlss5')),
 write_id text NOT NULL,
 payload jsonb NOT NULL, sha256 text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
 size_bytes bigint NOT NULL CHECK (size_bytes>0),
 artifact_store_id text, artifact_id text, artifact_version_id text,
 failure_reason text,
 created_at timestamptz NOT NULL DEFAULT now(), sealed_at timestamptz,
 PRIMARY KEY (organization_id,project_id,take_id),
 UNIQUE (take_id), UNIQUE (write_id),
 UNIQUE (organization_id,project_id,session_id,idempotency_key),
 FOREIGN KEY (organization_id,project_id,session_id) REFERENCES studio.world_stage_sessions(organization_id,project_id,session_id) ON DELETE RESTRICT,
 CHECK (end_frame>=start_frame),
 CHECK ((state='sealed')=(artifact_id IS NOT NULL AND artifact_store_id IS NOT NULL AND artifact_version_id IS NOT NULL AND sealed_at IS NOT NULL))
);
CREATE FUNCTION studio.world_stage_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'queued' OR NEW.resources_allocated OR NEW.never_allocated OR NEW.cleanup_receipt IS NOT NULL THEN
   RAISE EXCEPTION 'stage session must start queued and unallocated' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
 END IF;
 IF TG_OP='DELETE' THEN
  IF OLD.state NOT IN ('closed','failed') THEN
   RAISE EXCEPTION 'active stage session cannot be deleted' USING ERRCODE='23514';
  END IF;
  RETURN OLD;
 END IF;
 IF OLD.state IN ('closed','failed') THEN
  RAISE EXCEPTION 'terminal stage session is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.organization_id<>OLD.organization_id OR NEW.project_id<>OLD.project_id OR NEW.session_id<>OLD.session_id
  OR NEW.set_revision_id<>OLD.set_revision_id OR NEW.idempotency_key<>OLD.idempotency_key OR NEW.input_digest<>OLD.input_digest
  OR NEW.runtime_slot<>OLD.runtime_slot OR NEW.run_nonce<>OLD.run_nonce OR NEW.requested_by<>OLD.requested_by THEN
  RAISE EXCEPTION 'stage session identity is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.generation<OLD.generation OR NEW.command_seq<OLD.command_seq OR NEW.enhancer_revision<OLD.enhancer_revision OR NEW.seat_generation<OLD.seat_generation THEN
  RAISE EXCEPTION 'stage session counters are monotonic' USING ERRCODE='23514';
 END IF;
 IF OLD.resources_allocated AND NOT NEW.resources_allocated THEN
  RAISE EXCEPTION 'stage resource allocation cannot be forgotten' USING ERRCODE='23514';
 END IF;
 IF OLD.lease_id IS NOT NULL AND NEW.lease_id IS DISTINCT FROM OLD.lease_id THEN
  RAISE EXCEPTION 'stage lease identity is write-once' USING ERRCODE='23514';
 END IF;
 IF OLD.pod_uid IS NOT NULL AND (NEW.pod_uid IS DISTINCT FROM OLD.pod_uid OR NEW.container_id IS DISTINCT FROM OLD.container_id OR NEW.boot_id IS DISTINCT FROM OLD.boot_id) THEN
  RAISE EXCEPTION 'stage bind target is write-once' USING ERRCODE='23514';
 END IF;
 IF OLD.lease_granted_at IS NOT NULL AND NEW.lease_granted_at IS DISTINCT FROM OLD.lease_granted_at THEN
  RAISE EXCEPTION 'first grant time is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.state<>OLD.state AND NOT (
  (OLD.state='queued' AND NEW.state IN ('cooking','acquiring','sealing','failed')) OR
  (OLD.state='cooking' AND NEW.state IN ('acquiring','sealing','failed')) OR
  (OLD.state='acquiring' AND NEW.state IN ('streaming','sealing')) OR
  (OLD.state='streaming' AND NEW.state='sealing') OR
  (OLD.state='sealing' AND NEW.state IN ('closed','failed'))) THEN
  RAISE EXCEPTION 'invalid stage session state transition % -> %', OLD.state, NEW.state USING ERRCODE='23514';
 END IF;
 IF NEW.state='failed' AND OLD.state IN ('queued','cooking') AND (NEW.resources_allocated OR NOT NEW.never_allocated) THEN
  RAISE EXCEPTION 'allocated stage session must seal before failing' USING ERRCODE='23514';
 END IF;
 IF NEW.state IN ('closed','failed') AND NEW.resources_allocated AND NEW.cleanup_receipt IS NULL THEN
  RAISE EXCEPTION 'terminal stage session requires cleanup receipt' USING ERRCODE='23514';
 END IF;
 IF NEW.state IN ('closed','failed') AND NOT NEW.resources_allocated AND NOT NEW.never_allocated THEN
  RAISE EXCEPTION 'terminal stage session requires never-allocated marker or cleanup receipt' USING ERRCODE='23514';
 END IF;
 IF OLD.state='sealing' AND NEW.sealing_started_at IS DISTINCT FROM OLD.sealing_started_at THEN
  RAISE EXCEPTION 'sealing fence time is immutable' USING ERRCODE='23514';
 END IF;
 NEW.updated_at=clock_timestamp();
 RETURN NEW;
END $$;
CREATE TRIGGER world_stage_transition BEFORE INSERT OR UPDATE OR DELETE ON studio.world_stage_sessions
FOR EACH ROW EXECUTE FUNCTION studio.world_stage_transition();
CREATE FUNCTION studio.world_stage_command_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.status<>'pending' THEN
   IF NOT (NEW.kind IN ('enhancer_fallback','seat_transfer') AND NEW.status='applied') THEN
    RAISE EXCEPTION 'stage command must start pending' USING ERRCODE='23514';
   END IF;
  END IF;
  RETURN NEW;
 END IF;
 IF TG_OP='DELETE' THEN
  RAISE EXCEPTION 'stage command log is append-only' USING ERRCODE='23514';
 END IF;
 IF OLD.status<>'pending' THEN
  RAISE EXCEPTION 'settled stage command is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.organization_id<>OLD.organization_id OR NEW.project_id<>OLD.project_id OR NEW.session_id<>OLD.session_id
  OR NEW.command_seq<>OLD.command_seq OR NEW.generation<>OLD.generation OR NEW.kind<>OLD.kind
  OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key OR NEW.request_digest<>OLD.request_digest OR NEW.payload<>OLD.payload THEN
  RAISE EXCEPTION 'stage command request is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER world_stage_command_guard BEFORE INSERT OR UPDATE OR DELETE ON studio.world_stage_commands
FOR EACH ROW EXECUTE FUNCTION studio.world_stage_command_guard();
CREATE FUNCTION studio.world_stage_take_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'sealing' THEN
   RAISE EXCEPTION 'stage take must start sealing' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
 END IF;
 IF OLD.state='sealed' THEN
  RAISE EXCEPTION 'sealed stage take is immutable' USING ERRCODE='23514';
 END IF;
 IF TG_OP='DELETE' THEN
  IF OLD.state<>'failed' THEN
   RAISE EXCEPTION 'stage take in sealing cannot be deleted' USING ERRCODE='23514';
  END IF;
  RETURN OLD;
 END IF;
 IF OLD.state='failed' THEN
  RAISE EXCEPTION 'failed stage take is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.organization_id<>OLD.organization_id OR NEW.project_id<>OLD.project_id OR NEW.session_id<>OLD.session_id OR NEW.take_id<>OLD.take_id
  OR NEW.idempotency_key<>OLD.idempotency_key OR NEW.request_digest<>OLD.request_digest OR NEW.write_id<>OLD.write_id
  OR NEW.payload<>OLD.payload OR NEW.sha256<>OLD.sha256 OR NEW.size_bytes<>OLD.size_bytes
  OR NEW.start_frame<>OLD.start_frame OR NEW.end_frame<>OLD.end_frame OR NEW.look_reproducibility<>OLD.look_reproducibility THEN
  RAISE EXCEPTION 'stage take content is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.state NOT IN ('sealed','failed') THEN
  RAISE EXCEPTION 'invalid stage take transition' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER world_stage_take_guard BEFORE INSERT OR UPDATE OR DELETE ON studio.world_stage_takes
FOR EACH ROW EXECUTE FUNCTION studio.world_stage_take_guard();
CREATE FUNCTION studio.world_stage_truncate_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'stage ledger cannot be truncated' USING ERRCODE='23514';
END $$;
CREATE TRIGGER world_stage_truncate_guard BEFORE TRUNCATE ON studio.world_stage_runtime_slots FOR EACH STATEMENT EXECUTE FUNCTION studio.world_stage_truncate_guard();
CREATE TRIGGER world_stage_truncate_guard BEFORE TRUNCATE ON studio.world_stage_sessions FOR EACH STATEMENT EXECUTE FUNCTION studio.world_stage_truncate_guard();
CREATE TRIGGER world_stage_truncate_guard BEFORE TRUNCATE ON studio.world_stage_commands FOR EACH STATEMENT EXECUTE FUNCTION studio.world_stage_truncate_guard();
CREATE TRIGGER world_stage_truncate_guard BEFORE TRUNCATE ON studio.world_stage_takes FOR EACH STATEMENT EXECUTE FUNCTION studio.world_stage_truncate_guard();
CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio.world_stage_runtime_slots FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();
ALTER TABLE studio.world_stage_runtime_slots ENABLE ALWAYS TRIGGER world_handoff_gate;
CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio.world_stage_sessions FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();
ALTER TABLE studio.world_stage_sessions ENABLE ALWAYS TRIGGER world_handoff_gate;
CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio.world_stage_commands FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();
ALTER TABLE studio.world_stage_commands ENABLE ALWAYS TRIGGER world_handoff_gate;
CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio.world_stage_takes FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();
ALTER TABLE studio.world_stage_takes ENABLE ALWAYS TRIGGER world_handoff_gate;
