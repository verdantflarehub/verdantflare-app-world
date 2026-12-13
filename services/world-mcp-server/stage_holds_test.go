package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeHolds struct {
	mu       sync.Mutex
	holds    map[string]*StageHoldView
	created  []StageHoldCreateRequest
	released []string
	suggest  map[string]StageHoldSuggestion
}

func newFakeHolds() *fakeHolds {
	return &fakeHolds{holds: map[string]*StageHoldView{}, suggest: map[string]StageHoldSuggestion{}}
}

func (f *fakeHolds) CreateHold(_ context.Context, req StageHoldCreateRequest) (StageHoldView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req)
	if h, ok := f.holds[req.IdempotencyKey]; ok {
		return *h, nil
	}
	h := &StageHoldView{HoldID: "hold-" + req.IdempotencyKey, State: "waiting", ConfigKey: req.ConfigKey, DeadlineAt: req.DeadlineAt, BudgetMiB: req.BudgetMiB}
	f.holds[h.HoldID] = h
	f.holds[req.IdempotencyKey] = h
	return *h, nil
}

func (f *fakeHolds) GetHold(_ context.Context, id string) (StageHoldView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h, ok := f.holds[id]; ok {
		return *h, nil
	}
	return StageHoldView{}, errLeaseNotFound
}

func (f *fakeHolds) ReleaseHold(_ context.Context, id, _ string) (StageHoldView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	if h, ok := f.holds[id]; ok {
		h.State = "ending"
		return *h, nil
	}
	return StageHoldView{}, errLeaseNotFound
}

func (f *fakeHolds) ActiveHolds(context.Context) ([]StageHoldView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []StageHoldView
	seen := map[string]bool{}
	for _, h := range f.holds {
		if h.open() && !seen[h.HoldID] {
			seen[h.HoldID] = true
			out = append(out, *h)
		}
	}
	return out, nil
}

func (f *fakeHolds) SuggestBudget(_ context.Context, key string) (StageHoldSuggestion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.suggest[key], nil
}

func (f *fakeHolds) setState(id, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds[id].State = state
}

func TestStageHoldKeepsWarmReattachesAndSealsWhenHoldEnds(t *testing.T) {
	h := newStageHarness(t)
	holds := newFakeHolds()
	h.cp.Holds = holds
	key := stageConfigKey(h.rev, DefaultEnhancerSpec())
	holds.suggest[key] = StageHoldSuggestion{BudgetMiB: 25416, Measured: true}
	ctx := context.Background()

	until := h.clock.Now().Add(2 * time.Hour)
	res, err := h.cp.Open(ctx, h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "held", HoldUntil: &until})
	if err != nil {
		t.Fatal(err)
	}
	s := res.Session
	if s.Control.Hold == nil || s.Control.BudgetMiB != 25416 || len(holds.created) != 1 {
		t.Fatalf("hold not created with measured budget: %+v created=%+v", s.Control.Hold, holds.created)
	}
	if c := holds.created[0]; c.DeadlineAt == nil || !c.DeadlineAt.Equal(until) || c.ConfigKey != key || c.ActorUserID != h.auth.UserID {
		t.Fatalf("hold request: %+v", c)
	}
	if req := h.cp.acquireRequest(s); req.PeakBudgetMiB != 25416 {
		t.Fatalf("task lease must use the hold budget, got %d", req.PeakBudgetMiB)
	}
	s = h.stepUntil(s.SessionID, 10, stateIs(StageStreaming))

	// Idle beyond the business timeout keeps a held stage warm.
	h.clock.Advance(DefaultIdleTimeout + time.Minute)
	if err := h.cp.Step(ctx, s.SessionID); err != nil {
		t.Fatal(err)
	}
	if cur, _ := h.store.LoadSession(ctx, s.SessionID); cur.State != StageStreaming {
		t.Fatalf("held stage sealed on idle: %s/%s", cur.State, cur.SealingReason)
	}

	// Closing the page detaches only; reopening reattaches to the same warm stage.
	closed, err := h.cp.Close(ctx, h.auth, h.project, s.SessionID)
	if err != nil || closed.State != StageStreaming {
		t.Fatalf("close without release must keep the stage: %s %v", closed.State, err)
	}
	again, err := h.cp.Open(ctx, h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "second-open"})
	if err != nil || again.Session.SessionID != s.SessionID || !again.Replayed {
		t.Fatalf("reopen must reattach: %+v %v", again.Session.SessionID, err)
	}

	// The hold ends (deadline or administrator release): the stage seals.
	holds.setState(s.Control.Hold.HoldID, "ending")
	h.clock.Advance(stageHoldCheckInterval + time.Second)
	sealed := h.stepUntil(s.SessionID, 4, func(x StageSession) bool { return x.State == StageSealing || stageTerminal(x.State) })
	if sealed.SealingReason != SealHoldEnded {
		t.Fatalf("seal reason %q", sealed.SealingReason)
	}
}

func TestStageHoldReleaseOnCloseAndAdoptAdministratorHold(t *testing.T) {
	h := newStageHarness(t)
	holds := newFakeHolds()
	h.cp.Holds = holds
	ctx := context.Background()

	until := h.clock.Now().Add(time.Hour)
	res, err := h.cp.Open(ctx, h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "rel", HoldUntil: &until})
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Control.BudgetMiB != stageUnmeasuredBudgetMiB {
		t.Fatalf("unmeasured fallback budget, got %d", res.Session.Control.BudgetMiB)
	}
	s := h.stepUntil(res.Session.SessionID, 10, stateIs(StageStreaming))
	out, err := h.cp.CloseWithHold(ctx, h.auth, h.project, s.SessionID, true)
	if err != nil || out.State != StageSealing || len(holds.released) != 1 || holds.released[0] != s.Control.Hold.HoldID {
		t.Fatalf("release_hold close: %s %v released=%v", out.State, err, holds.released)
	}

	// An administrator-created hold with the same config key is adopted without hold_until.
	h2 := newStageHarness(t)
	holds2 := newFakeHolds()
	h2.cp.Holds = holds2
	key := stageConfigKey(h2.rev, DefaultEnhancerSpec())
	deadline := h2.clock.Now().Add(time.Hour)
	holds2.holds["admin-hold"] = &StageHoldView{HoldID: "admin-hold", State: "active", ConfigKey: key, DeadlineAt: &deadline, BudgetMiB: 20000}
	adopted := h2.open("plain")
	if adopted.Control.Hold == nil || adopted.Control.Hold.HoldID != "admin-hold" || adopted.Control.BudgetMiB != 20000 || len(holds2.created) != 0 {
		t.Fatalf("administrator hold not adopted: %+v", adopted.Control.Hold)
	}

	// hold_until in the past is rejected before any session is created.
	past := h2.clock.Now().Add(30 * time.Second)
	if _, err := h2.cp.Open(ctx, h2.auth, StageOpenRequest{ProjectID: h2.project, SetRevisionID: h2.rev, IdempotencyKey: "bad", HoldUntil: &past}); errCode(err) != "INVALID_ARGUMENT" {
		t.Fatalf("near-past hold_until must be rejected: %v", err)
	}
}
