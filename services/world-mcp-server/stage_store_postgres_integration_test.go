//go:build integration

package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/verdantflarehub/verdantflare-app-world/internal/testdb"
	"github.com/verdantflarehub/verdantflare-app-world/migrations"
)

func newPGStageHarness(t *testing.T) *stageHarness {
	t.Helper()
	ctx := context.Background()
	db := testdb.New(t)
	if err := migrations.ApplyFresh(ctx, db, 31, 32); err != nil {
		t.Fatal("migrate:", err)
	}
	if err := migrations.ActivateFresh(ctx, db); err != nil {
		t.Fatal("activate:", err)
	}
	h := newStageHarness(t)
	h.store = NewPostgresStageStore(db)
	h.cp = h.newControlPlane()
	return h
}

func TestPostgresStageLifecycleAndReceipt(t *testing.T) {
	h := newPGStageHarness(t)
	s := h.streaming("pg-k")
	k := 2700.0
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "c1"); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, EnhancerSpec{Mode: "on", Passes: 1, Intensity: 1, SplitX: 0.5}, &zero, "e1"); err != nil {
		t.Fatal(err)
	}
	take, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, recordReq("pg-take"))
	if err != nil || take.State != "sealed" {
		t.Fatal("take on postgres:", take.State, err)
	}
	if _, _, err := h.cp.VerifyTakeForReplay(context.Background(), h.auth, h.project, take.TakeID); err != nil {
		t.Fatal("jsonb round trip broke the canonical hash:", err)
	}
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(3 * time.Second)
	done := h.stepUntil(s.SessionID, 6, stateIs(StageClosed))
	if rc := cleanup(t, done); rc.LeaseState != "released" || !rc.PodGone {
		t.Fatalf("receipt %+v", rc)
	}
	// The runtime slot is free again for the next project.
	next := h.open("pg-k2")
	if next.SessionID == s.SessionID {
		t.Fatal("new key replayed old session")
	}
}

func TestPostgresStageConcurrentOpenAndBusySlot(t *testing.T) {
	h := newPGStageHarness(t)
	var wg sync.WaitGroup
	ids := make([]string, 20)
	errs := make([]error, 20)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "same"})
			ids[i], errs[i] = res.Session.SessionID, err
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatal("concurrent open", i, ids[i], errs[i])
		}
	}
	if _, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "same", IdleTimeoutSec: 9}); errCode(err) != "IDEMPOTENCY_CONFLICT" {
		t.Fatal(err)
	}
	if _, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "other"}); errCode(err) != "STAGE_RUNTIME_BUSY" {
		t.Fatal(err)
	}
}

func TestPostgresStageCloseRaceAndEnhancerCAS(t *testing.T) {
	h := newPGStageHarness(t)
	s := h.streaming("k")
	zero := int64(0)
	spec := EnhancerSpec{Mode: "on", Passes: 2, Intensity: 0.8, SplitX: 0.5}
	var wg sync.WaitGroup
	results := make([]string, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, spec, &zero, "")
			results[i] = errCode(err)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, r := range results {
		if r == "" {
			ok++
		} else if r != "ENHANCER_REVISION_CONFLICT" {
			t.Fatal("unexpected", r)
		}
	}
	if ok != 1 {
		t.Fatal("CAS winners", ok, results)
	}
	var cw sync.WaitGroup
	for i := 0; i < 8; i++ {
		cw.Add(1)
		go func() {
			defer cw.Done()
			k := 3300.0
			_, _ = h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "")
		}()
	}
	cw.Add(1)
	go func() {
		defer cw.Done()
		_, _ = h.cp.Close(context.Background(), h.auth, h.project, s.SessionID)
	}()
	cw.Wait()
	h.stepUntil(s.SessionID, 6, stateIs(StageClosed))
	k := 3000.0
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, ""); errCode(err) != "STAGE_SESSION_CLOSED" {
		t.Fatal(err)
	}
}
