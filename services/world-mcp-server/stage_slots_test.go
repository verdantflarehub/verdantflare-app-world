package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestDualStageAllocation(t *testing.T) {
	m := NewMemoryStageStore()
	ctx := context.Background()
	open := func(i int, rev string) (StageSession, bool, error) {
		id := fmt.Sprint(i)
		return m.OpenSession(ctx, StageSession{dual: true, RuntimeSlot: DefaultStageSlot, State: StageQueued, SessionID: id, IdempotencyKey: id, SetRevisionID: rev})
	}
	results := make(chan StageSession, 20)
	for i := 0; i < 20; i++ {
		go func(i int) {
			s, _, e := open(i, fmt.Sprint(i%2))
			if e != nil {
				t.Error(e)
			}
			results <- s
		}(i)
	}
	slots := map[string]string{}
	for i := 0; i < 20; i++ {
		s := <-results
		if old, ok := slots[s.RuntimeSlot]; ok && old != s.SessionID {
			t.Fatal("duplicate slot")
		}
		slots[s.RuntimeSlot] = s.SessionID
	}
	if len(slots) != 2 {
		t.Fatal(slots)
	}
	if _, _, e := open(21, "third"); !errors.Is(e, errStageRuntimeBusy) {
		t.Fatal(e)
	}
}

func TestStageListHidesForeignSession(t *testing.T) {
	f := newStageHTTPFixture(t)
	f.streamingSession(t)
	for _, foreign := range []bool{false, true} {
		u := f.user
		if foreign {
			f.org = "01a2bb85-7b84-78d5-bba0-f58b6e2af6e5"
		}
		status, out, _ := f.post(t, "/api/v1/world/stage/list", u, map[string]any{}, nil)
		if status != 200 || out["occupied"] != float64(1) || (len(out["items"].([]any)) == 0) != foreign {
			t.Fatalf("%d %v", status, out)
		}
	}
}
