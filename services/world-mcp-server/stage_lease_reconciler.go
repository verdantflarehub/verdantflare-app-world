package main

// Stage reconciler: drives every external side effect of a session from its
// persisted state. Each step reads the session, performs at most a bounded set
// of external calls without holding any database lock, then accepts the
// result with a CAS on (state, generation, lease identity). A per-session
// mutex serializes heartbeat / bind-target / release for the same lease.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	defaultHeartbeatInterval = 20 * time.Second
	defaultLeaseTTLSeconds   = 90
	defaultRuntimeLossGrace  = 30 * time.Second
	stagePeakBudgetMiB       = 24576
)

// Step advances one session by one reconcile pass.
func (cp *StageControlPlane) Step(ctx context.Context, sessionID string) error {
	unlock := cp.lockSession(sessionID)
	defer unlock()
	s, err := cp.Store.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if s.RuntimeSlot == secondSlot && cp.Second == nil && cp.Slot != secondSlot {
		return errDependency
	}
	if s.State == StageQueued || s.State == StageCooking {
		return cp.stepPrepare(ctx, s)
	}
	cp = cp.target(s)
	switch s.State {
	case StageAcquiring:
		return cp.stepAcquiring(ctx, s)
	case StageStreaming:
		return cp.stepStreaming(ctx, s)
	case StageSealing:
		return cp.stepSealing(ctx, s)
	}
	return nil
}

// ReconcileAll steps every non-terminal session once.
func (cp *StageControlPlane) ReconcileAll(ctx context.Context) error {
	sessions, err := cp.Store.ListActiveSessions(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range sessions {
		if err := cp.Step(ctx, s.SessionID); err != nil && !errors.Is(err, errStageNotFound) {
			errs = append(errs, fmt.Errorf("%s: %w", s.SessionID, err))
		}
	}
	return errors.Join(errs...)
}

// Run reconciles every tick and flushes split_x at 60 Hz until ctx ends.
// After a restart it resumes from persisted lease / intent / Pod identity
// without a second acquire or a second Pod.
func (cp *StageControlPlane) Run(ctx context.Context, tick time.Duration) {
	if tick <= 0 {
		tick = time.Second
	}
	reconcile := time.NewTicker(tick)
	split := time.NewTicker(time.Second / 60)
	defer reconcile.Stop()
	defer split.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-split.C:
			cp.FlushSplitX(ctx)
		case <-reconcile.C:
			_ = cp.ReconcileAll(ctx)
		}
	}
}

// mutateCAS applies fn only if the session is still in the observed state and
// generation; otherwise the external result is stale and is discarded.
func (cp *StageControlPlane) mutateCAS(ctx context.Context, seen StageSession, fn func(*StageSession) error) (StageSession, bool, error) {
	stale := false
	out, err := cp.Store.MutateSession(ctx, seen.OrganizationID, seen.ProjectID, seen.SessionID, func(s *StageSession) error {
		if s.State != seen.State || s.Generation != seen.Generation || s.LeaseID != seen.LeaseID {
			stale = true
			return errStageStaleGen
		}
		return fn(s)
	})
	if stale {
		return out, false, nil
	}
	return out, err == nil, err
}

// seal installs the sealing fence from the reconciler (CAS on observed state).
func (cp *StageControlPlane) seal(ctx context.Context, seen StageSession, reason, failure string) error {
	_, _, err := cp.mutateCAS(ctx, seen, func(s *StageSession) error {
		cp.beginSealing(s, reason, failure)
		return nil
	})
	return err
}

func (cp *StageControlPlane) stepPrepare(ctx context.Context, s StageSession) error {
	if cp.Second != nil && (s.Control.WaitingGPU || cp.Cooker == nil) {
		return cp.Store.ReserveStageGPU(ctx, s, StageCookStatus{}, cp.GPUInventory)
	}
	if cp.Cooker == nil {
		_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
			n.State, n.ResourcesAllocated = StageAcquiring, true
			return nil
		})
		return err
	}
	if cp.CookBase != nil {
		// Fixed Cook inputs (mother project + PSO recordings) are fetched by
		// Artifact version under the requesting user's authority before Cook.
		state, reason := cp.CookBase.Ensure(Authority{UserID: s.RequestedBy, OrganizationID: s.OrganizationID})
		if state != "ready" {
			_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
				if state == "failed" {
					n.State, n.NeverAllocated = StageFailed, true
					n.FailureReason = "COOK_FAILED: " + reason
				} else {
					n.State = StageCooking
				}
				return nil
			})
			return err
		}
	}
	pkgID := stageCookPackageID(s.SetRevisionID, s.Control.Rig.RigSHA256, s.Control.Rig.SceneGLBSHA256, cp.BasePackage)
	st, err := cp.Cooker.Ensure(ctx, StageCookRequest{PackageID: pkgID, SetRevisionID: s.SetRevisionID, RigSHA256: s.Control.Rig.RigSHA256, SceneGLBSHA256: s.Control.Rig.SceneGLBSHA256, BasePackage: cp.BasePackage})
	if err != nil {
		return err
	}
	if cp.Second != nil && st.State == "ready" {
		return cp.Store.ReserveStageGPU(ctx, s, st, cp.GPUInventory)
	}
	_, _, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
		n.Control.CookJob = st.Job
		switch st.State {
		case "ready":
			n.Control.CookCacheKey = st.CacheKey
			n.Control.CookManifest = st.ManifestSHA256
			n.State, n.ResourcesAllocated = StageAcquiring, true
		case "running":
			n.State = StageCooking
		case "failed":
			n.State, n.NeverAllocated = StageFailed, true
			n.FailureReason = "COOK_FAILED: " + st.Reason
		default:
			return fmt.Errorf("unknown cook state %q", st.State)
		}
		return nil
	})
	return err
}

func (cp *StageControlPlane) acquireRequest(s StageSession) StageAcquireRequest {
	ttl := cp.LeaseTTLSeconds
	if ttl <= 0 {
		ttl = defaultLeaseTTLSeconds
	}
	peak := s.Control.BudgetMiB
	if peak <= 0 {
		peak = cp.PeakBudgetMiB
	}
	if peak <= 0 {
		peak = stagePeakBudgetMiB
	}
	return StageAcquireRequest{CandidateGPUUUIDs: s.Control.CandidateGPUUUIDs,
		IdempotencyKey: "stage-acquire-" + s.SessionID, ConsumerKind: "world_stage_ue5", TaskID: s.SessionID, AttemptID: s.RunNonce,
		StageID: "l1_stage", CardCount: 1, K8sSlotsRequired: 1, PeakBudgetMiB: peak, StartupFreeMiB: peak, PriorityClass: "human_wake",
		TTLSeconds: ttl, RunNonce: s.RunNonce,
	}
}

func recordLease(n *StageSession, dec StageLeaseDecision, now time.Time) {
	if n.LeaseID == "" {
		n.LeaseID = dec.LeaseID
	}
	n.LeaseState = dec.State
	n.LeaseVersion = dec.Version
	n.Control.LeaseExpiresAt = dec.ExpiresAt
	if dec.Granted() && n.LeaseGrantedAt == nil {
		n.FencingToken = dec.FencingToken
		n.GPUUUIDs = append([]string(nil), dec.GPUUUIDs...)
		n.Control.NodeUID = dec.NodeUID
		t := now
		n.LeaseGrantedAt = &t
	}
}

func sameGPUSet(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// leaseOp runs a version-guarded lease call. On 409 LEASE_VERSION_CONFLICT it
// re-reads the lease with GET and retries with the fresh version under a new
// idempotency key (the key embeds the version, so a changed body never reuses
// an old key; a lost response retries the identical key and body).
func (cp *StageControlPlane) leaseOp(ctx context.Context, s StageSession, op func(version int64) (StageLeaseDecision, error)) (StageLeaseDecision, error) {
	version := s.LeaseVersion
	for attempt := 0; attempt < 3; attempt++ {
		dec, err := op(version)
		if !errors.Is(err, errLeaseVersionConflict) {
			return dec, err
		}
		cur, gerr := cp.Leases.Get(ctx, s.LeaseID)
		if gerr != nil {
			return StageLeaseDecision{}, gerr
		}
		if s.FencingToken > 0 && cur.FencingToken > 0 && cur.FencingToken != s.FencingToken {
			return cur, errLeaseFencingRevoked
		}
		if cur.Terminal() {
			return cur, errLeaseNotActive
		}
		version = cur.Version
	}
	return StageLeaseDecision{}, errLeaseVersionConflict
}

func (cp *StageControlPlane) stepAcquiring(ctx context.Context, s StageSession) error {
	now := cp.now()
	if cp.Leases == nil || cp.Engine == nil {
		return stageErr(503, "DEPENDENCY_UNAVAILABLE", "stage control proxy unavailable")
	}
	// (a) acquire with a persisted idempotency key; 202 is never a grant.
	if s.LeaseID == "" {
		dec, _, err := cp.Leases.Acquire(ctx, cp.acquireRequest(s))
		if err != nil {
			if errors.Is(err, errDependency) {
				return err
			}
			return cp.seal(ctx, s, SealLeaseRejected, "ACQUIRE_REJECTED: "+err.Error())
		}
		_, _, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
			recordLease(n, dec, now)
			return nil
		})
		return err
	}
	// (b) waiting for a grant: only GET, never warm.
	if s.LeaseGrantedAt == nil {
		dec, err := cp.Leases.Get(ctx, s.LeaseID)
		if err != nil {
			if errors.Is(err, errLeaseNotFound) {
				return cp.seal(ctx, s, SealLeaseExpired, "LEASE_NOT_FOUND")
			}
			return err
		}
		if dec.Terminal() {
			return cp.seal(ctx, s, SealLeaseExpired, "LEASE_"+strings.ToUpper(dec.State)+"_BEFORE_GRANT")
		}
		_, _, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
			recordLease(n, dec, now)
			return nil
		})
		return err
	}
	// The 60 s unbound window counts from the first grant; heartbeats never
	// extend it.
	if s.BoundAt == nil && now.Sub(*s.LeaseGrantedAt) > cp.dur(cp.BindDeadline, UnboundBindDeadline) {
		return cp.seal(ctx, s, SealBindDeadline, "UNBOUND_BIND_DEADLINE")
	}
	// (c) granted: scale world-stage-ue5 0 -> 1 with the leaseId.
	if !s.Control.Warmed {
		active, e := cp.Store.ListActiveSessions(ctx)
		if e != nil {
			return e
		}
		for _, other := range active {
			if other.SessionID == s.SessionID || stageTerminal(other.State) {
				continue
			}
			for _, gpu := range other.GPUUUIDs {
				if len(s.GPUUUIDs) > 0 && gpu == s.GPUUUIDs[0] {
					return cp.seal(ctx, s, SealGPUMismatch, "GPU_ALREADY_RESERVED")
				}
			}
		}
		if err := cp.Engine.Warm(ctx, s.LeaseID); err != nil {
			if errors.Is(err, errDependency) && !strings.Contains(err.Error(), "LEASE_REQUIRED") && !strings.Contains(err.Error(), "APP_STOPPED") {
				return err
			}
			return cp.seal(ctx, s, SealWarmRejected, "WARM_REJECTED")
		}
		_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
			n.Control.Warmed, n.Control.WarmedAt = true, now
			return nil
		})
		return err
	}
	// (d) Pod ready: verify GPU UUID and bind the real target.
	if cp.Runtime == nil {
		return stageErr(503, "DEPENDENCY_UNAVAILABLE", "stage runtime unavailable")
	}
	if s.BoundAt != nil {
		return cp.startBoundRuntime(ctx, s)
	}
	id, err := cp.Runtime.Identity(ctx)
	if err != nil {
		return nil // Pod not reachable yet; the bind deadline still runs.
	}
	if id.ExitCode != nil {
		if *id.ExitCode == 77 {
			return cp.seal(ctx, s, SealGPUMismatch, "RUNTIME_EXIT_77_GPU_UUID_MISMATCH")
		}
		return cp.seal(ctx, s, SealRuntimeExited, fmt.Sprintf("RUNTIME_EXITED_%d", *id.ExitCode))
	}
	if id.ProtocolVersion != StageRuntimeProtocol {
		return cp.seal(ctx, s, SealProtocolMismatch, "RUNTIME_PROTOCOL_MISMATCH: "+id.ProtocolVersion)
	}
	if !id.Ready {
		return nil
	}
	if len(id.GPUUUIDs) == 0 {
		return cp.seal(ctx, s, SealGPUMismatch, "ACTUAL_GPU_UUID_MISMATCH")
	}
	if id.PodUID == "" || id.ContainerID == "" || id.BootID == "" {
		return nil
	}
	resolvedNodeUID := strings.TrimSpace(id.NodeUID)
	if resolvedNodeUID == "" {
		resolvedNodeUID = strings.TrimSpace(s.Control.NodeUID)
	}
	dec, err := cp.leaseOp(ctx, s, func(version int64) (StageLeaseDecision, error) {
		return cp.Leases.BindTarget(ctx, s.LeaseID, StageBindRequest{
			IdempotencyKey: fmt.Sprintf("stage-bind-%s-v%d", s.SessionID, version), FencingToken: s.FencingToken, ExpectedVersion: version,
			TTLSeconds: cp.LeaseTTLSeconds, NodeUID: resolvedNodeUID, PodUID: id.PodUID, ContainerID: id.ContainerID, BootID: id.BootID,
			ActualGPUUUIDs: id.GPUUUIDs, RunNonce: s.RunNonce,
		})
	})
	if err != nil {
		if errors.Is(err, errDependency) {
			return err
		}
		if errors.Is(err, errLeaseTopology) {
			return cp.seal(ctx, s, SealGPUMismatch, "ACTUAL_GPU_UUID_MISMATCH")
		}
		return cp.seal(ctx, s, SealLeaseRejected, "BIND_TARGET_REJECTED: "+err.Error())
	}
	if !sameGPUSet(dec.GPUUUIDs, id.GPUUUIDs) {
		return cp.seal(ctx, s, SealGPUMismatch, "ACTUAL_GPU_UUID_MISMATCH")
	}
	caps := negotiateEnhancer(id)
	bound, ok, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
		recordLease(n, dec, now)
		n.FencingToken = dec.FencingToken
		n.GPUUUIDs = append([]string(nil), dec.GPUUUIDs...)
		t := now
		n.PodUID, n.ContainerID, n.BootID, n.BoundAt = id.PodUID, id.ContainerID, id.BootID, &t
		n.Control.NodeUID = resolvedNodeUID
		n.Control.RuntimeImage = id.ImageDigest
		if n.Control.CookManifest == "" {
			n.Control.CookManifest = id.CookManifestSHA256
		}
		if len(id.RTCConfig) > 0 {
			n.Control.RTCConfig = id.RTCConfig
		}
		n.Control.LastHeartbeatAt = now
		n.LastActivityAt = now
		n.Control.Enhancer.Capabilities = caps
		if !caps.Available && n.Control.Enhancer.Spec.Mode != "off" {
			n.Control.Enhancer.Spec.Mode = "off"
		}
		return nil
	})
	if err != nil || !ok {
		return err
	}
	return cp.startBoundRuntime(ctx, bound)
}

func (cp *StageControlPlane) startBoundRuntime(ctx context.Context, s StageSession) error {
	if err := cp.Runtime.Start(ctx, s, s.GPUUUIDs[0]); err != nil {
		if errors.Is(err, errDependency) {
			return err
		}
		return cp.seal(ctx, s, SealWarmRejected, "STAGE_START_FAILED: "+err.Error())
	}
	s2, ok, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
		n.State = StageStreaming
		return nil
	})
	if err != nil || !ok {
		return err
	}
	if s2.Control.Enhancer.Spec.Mode != "off" {
		cp.pushInitialEnhancer(ctx, s2)
	}
	return nil
}

// negotiateEnhancer reports capabilities honestly: E2 is never advertised,
// and a runtime without NGX degrades to E0 without failing the session.
func negotiateEnhancer(id StageRuntimeIdentity) EnhancerCapabilities {
	caps := EnhancerCapabilities{ActiveTransport: "e0", SupportedTransports: []string{"e0"}, E2Status: StageE2Status, RuntimeVersion: StageNGXRuntime, Preset: StagePreset}
	if id.Enhancer.RuntimeVersion != "" {
		caps.RuntimeVersion = id.Enhancer.RuntimeVersion
	}
	if id.Enhancer.Preset != "" {
		caps.Preset = id.Enhancer.Preset
	}
	if !id.Enhancer.Available {
		caps.UnavailableReason = id.Enhancer.Reason
		if caps.UnavailableReason == "" {
			caps.UnavailableReason = "NGX_UNAVAILABLE"
		}
		return caps
	}
	if containsString(id.Enhancer.SupportedTransports, "e1") {
		caps.SupportedTransports = []string{"e0", "e1"}
		caps.ActiveTransport = "e1"
	}
	if id.Enhancer.ActiveTransport == "e0" || id.Enhancer.ActiveTransport == "e1" {
		if containsString(caps.SupportedTransports, id.Enhancer.ActiveTransport) {
			caps.ActiveTransport = id.Enhancer.ActiveTransport
		}
	}
	caps.Available = true
	return caps
}

// pushInitialEnhancer applies initial_enhancer once streaming begins.
func (cp *StageControlPlane) pushInitialEnhancer(ctx context.Context, s StageSession) {
	spec := s.Control.Enhancer.Spec
	digest, _, _ := canonicalDigest(map[string]any{"kind": "enhancer_set", "initial": spec})
	var rc StageRuntimeCommand
	_, cmd, replayed, err := cp.Store.AppendCommand(ctx, s.OrganizationID, s.ProjectID, s.SessionID, StageCommand{Kind: "enhancer_set", IdempotencyKey: "initial-enhancer", RequestDigest: digest}, func(n *StageSession, c *StageCommand) error {
		if err := requireStreaming(n); err != nil {
			return err
		}
		n.EnhancerRevision++
		n.Control.Enhancer.Revision = n.EnhancerRevision
		eff := n.Control.Enhancer.Spec
		if eff.Transport == "" {
			eff.Transport = n.Control.Enhancer.Capabilities.ActiveTransport
		}
		rc = StageRuntimeCommand{SessionGeneration: c.Generation, CommandSeq: c.CommandSeq, Kind: "enhancer_set", Enhancer: &eff, WorkerGeneration: n.Control.Enhancer.WorkerGeneration}
		var err error
		c.Payload, err = json.Marshal(rc)
		return err
	})
	if err != nil || replayed {
		return
	}
	_, _ = cp.applyAndSettle(ctx, s.OrganizationID, s.ProjectID, s.SessionID, cmd, rc, func(n *StageSession, c *StageCommand, r StageRuntimeCommand) {
		n.Control.Enhancer.AppliedRevision = n.Control.Enhancer.Revision
		n.Control.Enhancer.ActiveMode = r.Enhancer.Mode
	}, false)
}

func (cp *StageControlPlane) stepStreaming(ctx context.Context, s StageSession) error {
	now := cp.now()
	// Runtime events: fallback / recovery / process exit (incl. exit 77).
	if cp.Runtime != nil {
		events, err := cp.Runtime.Events(ctx, s.Control.EventCursor)
		if err != nil {
			first, _ := cp.runtimeLost.LoadOrStore(s.SessionID, now)
			if now.Sub(first.(time.Time)) > cp.dur(cp.RuntimeLossGrace, defaultRuntimeLossGrace) {
				cp.runtimeLost.Delete(s.SessionID)
				return cp.seal(ctx, s, SealRuntimeExited, "RUNTIME_UNREACHABLE")
			}
		} else {
			cp.runtimeLost.Delete(s.SessionID)
			for _, ev := range events {
				sealed, err := cp.handleEvent(ctx, s, ev)
				if err != nil {
					return err
				}
				if sealed {
					return nil
				}
				if s, err = cp.Store.LoadSession(ctx, s.SessionID); err != nil {
					return err
				}
			}
		}
	}
	if s.State != StageStreaming {
		return nil
	}
	// A held stage ignores business idle and seals when its hold ends.
	if s.Control.Hold != nil {
		ended, err := cp.holdEnded(ctx, s)
		if err != nil {
			return err
		}
		if ended {
			return cp.seal(ctx, s, SealHoldEnded, "")
		}
		if s, err = cp.Store.LoadSession(ctx, s.SessionID); err != nil {
			return err
		}
	} else if now.Sub(s.LastActivityAt) >= time.Duration(s.IdleTimeoutSec)*time.Second {
		// Business idle: only validated user activity counts.
		return cp.seal(ctx, s, SealIdleTimeout, "")
	}
	// Scheduler heartbeat (never touches LastActivityAt).
	if now.Sub(s.Control.LastHeartbeatAt) < cp.dur(cp.HeartbeatInterval, defaultHeartbeatInterval) {
		return nil
	}
	seq := s.Control.HeartbeatSeq + 1
	dec, err := cp.leaseOp(ctx, s, func(version int64) (StageLeaseDecision, error) {
		return cp.Leases.Heartbeat(ctx, s.LeaseID, StageHeartbeatRequest{
			IdempotencyKey: fmt.Sprintf("stage-hb-%s-%d-v%d", s.SessionID, seq, version), FencingToken: s.FencingToken, ExpectedVersion: version,
			TTLSeconds: cp.LeaseTTLSeconds, PodUID: s.PodUID, ContainerID: s.ContainerID, BootID: s.BootID, RunNonce: s.RunNonce,
		})
	})
	if err != nil {
		if errors.Is(err, errLeaseFencingRevoked) || errors.Is(err, errLeaseNotActive) || errors.Is(err, errLeaseNotFound) {
			return cp.seal(ctx, s, SealLeaseExpired, "LEASE_LOST: "+err.Error())
		}
		return err
	}
	if dec.Terminal() {
		return cp.seal(ctx, s, SealLeaseExpired, "LEASE_"+strings.ToUpper(dec.State))
	}
	_, _, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
		n.LeaseState, n.LeaseVersion = dec.State, dec.Version
		n.Control.LeaseExpiresAt = dec.ExpiresAt
		n.Control.LastHeartbeatAt = now
		n.Control.HeartbeatSeq = seq
		return nil
	})
	return err
}

// handleEvent applies one runtime event. Event application is idempotent by
// event sequence (cursor + command idempotency key evt-<seq>).
func (cp *StageControlPlane) handleEvent(ctx context.Context, s StageSession, ev StageRuntimeEvent) (bool, error) {
	if ev.Seq <= s.Control.EventCursor {
		return false, nil
	}
	advance := func() error {
		_, err := cp.Store.MutateSession(ctx, s.OrganizationID, s.ProjectID, s.SessionID, func(n *StageSession) error {
			if ev.Seq > n.Control.EventCursor {
				n.Control.EventCursor = ev.Seq
			}
			return nil
		})
		return err
	}
	switch ev.Type {
	case "walk.stopped":
		_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
			if ev.Seq <= n.Control.EventCursor {
				return nil
			}
			n.Control.EventCursor = ev.Seq
			w := ev.Walk
			if w != nil && w.SessionID == n.SessionID && w.SeatGeneration == n.Control.Seat.Generation && w.CameraID == n.Control.Camera.CameraID {
				n.Control.Camera.PositionM = UEToGLTFPosition(w.Location)
				n.Control.Camera.RotationXYZW = UEToGLTFRotation(w.Rotation)
				n.LastActivityAt = cp.now()
			}
			return nil
		})
		return false, err
	case "process.exited":
		code := -1
		if ev.ExitCode != nil {
			code = *ev.ExitCode
		}
		reason, failure := SealRuntimeExited, fmt.Sprintf("RUNTIME_EXITED_%d", code)
		if code == 77 {
			reason, failure = SealGPUMismatch, "RUNTIME_EXIT_77_GPU_UUID_MISMATCH"
		}
		_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
			n.Control.EventCursor = ev.Seq
			cp.beginSealing(n, reason, failure)
			return nil
		})
		return true, err
	case "enhancer.fallback", "enhancer.recover_failed":
		now := cp.now()
		digest, _, _ := canonicalDigest(ev)
		_, _, _, err := cp.Store.AppendCommand(ctx, s.OrganizationID, s.ProjectID, s.SessionID, StageCommand{Kind: "enhancer_fallback", IdempotencyKey: fmt.Sprintf("evt-%d", ev.Seq), RequestDigest: digest}, func(n *StageSession, c *StageCommand) error {
			if err := requireStreaming(n); err != nil {
				return err
			}
			es := &n.Control.Enhancer
			from := es.ActiveMode
			if ev.FromMode != "" {
				from = ev.FromMode
			}
			reason := ev.Reason
			if reason == "" {
				reason = "SIDECAR_EXITED"
			}
			es.ActiveMode = "off"
			es.Fallback = EnhancerFallback{Active: true, Reason: reason, FrameID: ev.FrameID, FromMode: from, At: now, CooldownUntil: now.Add(cp.dur(cp.Cooldown, FallbackCooldown)), Count: es.Fallback.Count + 1}
			frame := ev.FrameID
			c.Status, c.AppliedFrameID, c.AppliedAt = "applied", &frame, &now
			c.Payload, _ = json.Marshal(map[string]any{"event": ev.Type, "reason": reason, "from_mode": from, "active_mode": "off", "frame_id": ev.FrameID, "worker_generation": ev.WorkerGeneration})
			c.AppliedPayload = c.Payload
			if ev.Seq > n.Control.EventCursor {
				n.Control.EventCursor = ev.Seq
			}
			if frame > n.Control.LastFrameID {
				n.Control.LastFrameID = frame
			}
			return nil
		})
		if err != nil && !errors.Is(err, errStageClosing) && !errors.Is(err, errStageClosed) {
			return false, err
		}
		return false, advance()
	case "enhancer.recovered":
		now := cp.now()
		digest, _, _ := canonicalDigest(ev)
		_, cmd, _, err := cp.Store.AppendCommand(ctx, s.OrganizationID, s.ProjectID, s.SessionID, StageCommand{Kind: "enhancer_recover", IdempotencyKey: fmt.Sprintf("evt-%d", ev.Seq), RequestDigest: digest}, func(n *StageSession, c *StageCommand) error {
			if err := requireStreaming(n); err != nil {
				return err
			}
			es := &n.Control.Enhancer
			if !es.Fallback.Active || ev.WorkerGeneration != es.WorkerGeneration {
				return errStageStaleGen // stale recovery from an older worker
			}
			es.ActiveMode = es.Spec.Mode
			es.Fallback.Active, es.Fallback.RecoverIssued = false, false
			c.HistoryReset = true
			c.Payload, _ = json.Marshal(map[string]any{"event": ev.Type, "active_mode": es.ActiveMode, "frame_id": ev.FrameID, "worker_generation": ev.WorkerGeneration, "history_reset": true})
			if ev.Seq > n.Control.EventCursor {
				n.Control.EventCursor = ev.Seq
			}
			if ev.FrameID > n.Control.LastFrameID {
				n.Control.LastFrameID = ev.FrameID
			}
			return nil
		})
		if err == nil && cmd.Status == "pending" {
			// Recovery records start pending (append-only guard) and settle at
			// the runtime-confirmed first frame, which carries history_reset=1.
			_, _, err = cp.Store.SettleCommand(ctx, s.OrganizationID, s.ProjectID, s.SessionID, cmd.CommandSeq, func(n *StageSession, sc *StageCommand) error {
				frame := ev.FrameID
				sc.Status, sc.AppliedFrameID, sc.AppliedAt, sc.AppliedPayload = "applied", &frame, &now, sc.Payload
				return nil
			})
		}
		if err != nil && !errors.Is(err, errStageStaleGen) && !errors.Is(err, errStageClosing) && !errors.Is(err, errStageClosed) {
			return false, err
		}
		return false, advance()
	}
	return false, advance()
}

// stageCleanupReceipt is the persisted settlement proof for a terminal session.
type stageCleanupReceipt struct {
	LeaseID        string            `json:"lease_id,omitempty"`
	LeaseState     string            `json:"lease_state"`
	LeaseVersion   int64             `json:"lease_version"`
	ReclaimMode    string            `json:"reclaim_mode"`
	ScaledToZero   bool              `json:"scaled_to_zero"`
	WorkerSettled  bool              `json:"worker_settled"`
	PodGone        bool              `json:"pod_gone"`
	Engine         StageEngineStatus `json:"engine_status"`
	BindTarget     map[string]string `json:"bind_target,omitempty"`
	SealingReason  string            `json:"sealing_reason"`
	SealingStarted time.Time         `json:"sealing_started_at"`
	SettledAt      time.Time         `json:"settled_at"`
	ElapsedMS      int64             `json:"elapsed_ms"`
	WithinDeadline bool              `json:"within_deadline"`
}

func (cp *StageControlPlane) finalize(ctx context.Context, s StageSession, receipt *stageCleanupReceipt) error {
	_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
		if receipt != nil {
			raw, err := json.Marshal(receipt)
			if err != nil {
				return err
			}
			n.CleanupReceipt = raw
		} else {
			n.NeverAllocated = true
		}
		if sealingIsVoluntary(n.SealingReason) {
			n.State = StageClosed
		} else {
			n.State = StageFailed
			if n.FailureReason == "" {
				n.FailureReason = strings.ToUpper(n.SealingReason)
			}
		}
		return nil
	})
	return err
}

func (cp *StageControlPlane) stepSealing(ctx context.Context, s StageSession) error {
	now := cp.now()
	if !s.ResourcesAllocated {
		return cp.finalize(ctx, s, nil)
	}
	if cp.Leases == nil || cp.Engine == nil {
		return stageErr(503, "DEPENDENCY_UNAVAILABLE", "stage control proxy unavailable")
	}
	overdue := s.SealingStartedAt != nil && now.Sub(*s.SealingStartedAt) > cp.dur(cp.SettleDeadline, SealSettleDeadline)
	note := func(msg string) error {
		_, _, err := cp.mutateCAS(ctx, s, func(n *StageSession) error {
			n.Control.Reclaim.LastError = msg
			n.Control.Reclaim.LastAttemptAt = now
			n.Control.Reclaim.Overdue = n.Control.Reclaim.Overdue || overdue
			return nil
		})
		return err
	}
	// Recover a lost acquire response with the original key and body.
	if s.LeaseID == "" {
		dec, _, err := cp.Leases.Acquire(ctx, cp.acquireRequest(s))
		if err != nil {
			if errors.Is(err, errDependency) {
				return note("ACQUIRE_REPLAY_UNAVAILABLE")
			}
			// The scheduler refused the original request: nothing was granted.
			return cp.finalize(ctx, s, &stageCleanupReceipt{LeaseState: "never_granted", ReclaimMode: "none", SealingReason: s.SealingReason, SealingStarted: *s.SealingStartedAt, SettledAt: now, ElapsedMS: now.Sub(*s.SealingStartedAt).Milliseconds(), WithinDeadline: !overdue, PodGone: true, WorkerSettled: true})
		}
		_, _, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
			recordLease(n, dec, now)
			return nil
		})
		return err
	}
	// 1. operator-engine reclaim (scale 1 -> 0) with leaseId.
	r := s.Control.Reclaim
	if s.Control.Warmed && (!r.ReclaimRequested || !r.WorkerSettled || !r.ScaledToZero) {
		res, err := cp.Engine.Reclaim(ctx, s.LeaseID)
		if err != nil {
			return note("RECLAIM_UNAVAILABLE")
		}
		var ok bool
		if s, ok, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
			n.Control.Reclaim.ReclaimRequested = true
			n.Control.Reclaim.ScaledToZero = res.ScaledToZero
			n.Control.Reclaim.WorkerSettled = res.WorkerSettled
			n.Control.Reclaim.Overdue = n.Control.Reclaim.Overdue || overdue
			return nil
		}); err != nil || !ok {
			return err
		}
		r = s.Control.Reclaim
	}
	// 2. Pod must actually be gone (scaledToZero is not workerSettled, and
	//    neither is a scheduler release).
	podGone := true
	var engine StageEngineStatus
	if s.Control.Warmed {
		var err error
		engine, err = cp.Engine.Status(ctx)
		if err != nil {
			return note("ENGINE_STATUS_UNAVAILABLE")
		}
		podGone = engine.DesiredReplicas == 0 && engine.ReadyReplicas == 0 && r.WorkerSettled
	}
	// 3. Lease settlement through the node-verified container_exited path.
	lease, err := cp.Leases.Get(ctx, s.LeaseID)
	if err != nil {
		if errors.Is(err, errLeaseNotFound) && !s.Control.Warmed && s.LeaseGrantedAt == nil {
			return cp.finalize(ctx, s, cp.receipt(s, StageLeaseDecision{State: "never_granted"}, engine, true, now, overdue, "none"))
		}
		return note("LEASE_READ_UNAVAILABLE")
	}
	if lease.State == "released" && podGone {
		return cp.finalize(ctx, s, cp.receipt(s, lease, engine, podGone, now, overdue, "container_exited"))
	}
	if lease.State == "expired" {
		// The scheduler withholds the card until its own node verifier proves
		// zero; we only finalize once our Pod is provably gone.
		if podGone {
			return cp.finalize(ctx, s, cp.receipt(s, lease, engine, podGone, now, overdue, "container_exited"))
		}
		return note("WAITING_POD_EXIT_AFTER_EXPIRY")
	}
	neverBound := s.BoundAt == nil || s.PodUID == ""
	neverGranted := s.LeaseGrantedAt == nil && !s.Control.Warmed && (lease.State == "queued" || lease.State == "draining")
	if !neverGranted && !podGone {
		return note("WAITING_POD_EXIT")
	}
	attempt := r.ReleaseAttempts + 1
	dec, err := cp.leaseOp(ctx, StageSession{LeaseID: s.LeaseID, FencingToken: s.FencingToken, LeaseVersion: lease.Version}, func(version int64) (StageLeaseDecision, error) {
		req := StageReleaseRequest{IdempotencyKey: fmt.Sprintf("stage-release-%s-v%d", s.SessionID, version), FencingToken: s.FencingToken, ExpectedVersion: version, RunNonce: s.RunNonce}
		if neverGranted || neverBound {
			req.WorkerSettled = true
			req.ReclaimMode = "abort_unstarted"
		} else {
			req.WorkerSettled = true
			req.ReclaimMode = "container_exited"
			req.PodUID, req.ContainerID, req.BootID = s.PodUID, s.ContainerID, s.BootID
			req.ReclaimProof = map[string]any{"mode": "container_exited", "pod_uid": s.PodUID, "container_id": s.ContainerID, "boot_id": s.BootID, "gpu_uuids": s.GPUUUIDs, "scaled_to_zero": r.ScaledToZero, "worker_settled": r.WorkerSettled, "desired_replicas": engine.DesiredReplicas, "ready_replicas": engine.ReadyReplicas}
		}
		return cp.Leases.Release(ctx, s.LeaseID, req)
	})
	if err != nil {
		_, _, _ = cp.mutateCAS(ctx, s, func(n *StageSession) error {
			n.Control.Reclaim.ReleaseAttempts = attempt
			n.Control.Reclaim.LastError = "RELEASE: " + err.Error()
			n.Control.Reclaim.LastAttemptAt = now
			n.Control.Reclaim.Overdue = n.Control.Reclaim.Overdue || overdue
			return nil
		})
		return nil // fail closed: stay sealing, retry next pass
	}
	if dec.State != "released" {
		return note("RELEASE_PENDING_" + strings.ToUpper(dec.State))
	}
	mode := "container_exited"
	if neverGranted || neverBound {
		mode = "abort_unstarted"
	}
	return cp.finalize(ctx, s, cp.receipt(s, dec, engine, podGone || neverGranted, now, overdue, mode))
}

func (cp *StageControlPlane) receipt(s StageSession, lease StageLeaseDecision, engine StageEngineStatus, podGone bool, now time.Time, overdue bool, mode string) *stageCleanupReceipt {
	started := now
	if s.SealingStartedAt != nil {
		started = *s.SealingStartedAt
	}
	rc := &stageCleanupReceipt{LeaseID: s.LeaseID, LeaseState: lease.State, LeaseVersion: lease.Version, ReclaimMode: mode, ScaledToZero: s.Control.Reclaim.ScaledToZero || !s.Control.Warmed,
		WorkerSettled: s.Control.Reclaim.WorkerSettled || !s.Control.Warmed, PodGone: podGone, Engine: engine, SealingReason: s.SealingReason, SealingStarted: started, SettledAt: now,
		ElapsedMS: now.Sub(started).Milliseconds(), WithinDeadline: !overdue && now.Sub(started) <= cp.dur(cp.SettleDeadline, SealSettleDeadline)}
	if s.PodUID != "" {
		rc.BindTarget = map[string]string{"pod_uid": s.PodUID, "container_id": s.ContainerID, "boot_id": s.BootID}
	}
	return rc
}
