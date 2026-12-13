package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Exclusive card holds ("保持到"). A held stage keeps its pod warm on the held card
// until the hold ends: closing the page or idling does not seal it, a later open of
// the same project and set revision reattaches to it, and the reconciler seals it as
// soon as the hold leaves waiting/active. Holds are created and read through the
// world-stage-ue5 control proxy, so world-stage-ue5 is always the holder.

const (
	// Fallback budget when the set revision has no measured peak: 24,576 x 1.2.
	stageUnmeasuredBudgetMiB = 29492
	stageHoldCheckInterval   = 15 * time.Second
	SealHoldEnded            = "hold_ended"
)

// StageHold is persisted inside the session control document (no schema change).
type StageHold struct {
	HoldID    string     `json:"hold_id"`
	State     string     `json:"state"`
	HoldUntil *time.Time `json:"hold_until,omitempty"`
	ConfigKey string     `json:"config_key"`
	BudgetMiB int64      `json:"budget_mib"`
	Measured  bool       `json:"budget_measured"`
	CheckedAt time.Time  `json:"checked_at"`
}

// StageHoldView is the scheduler's view of one hold.
type StageHoldView struct {
	HoldID         string     `json:"hold_id"`
	State          string     `json:"state"`
	ConfigKey      string     `json:"config_key"`
	DeadlineAt     *time.Time `json:"deadline_at"`
	BudgetMiB      int64      `json:"budget_mib"`
	BudgetMeasured bool       `json:"budget_measured"`
}

func (h StageHoldView) open() bool { return h.State == "waiting" || h.State == "active" }

type StageHoldSuggestion struct {
	BudgetMiB int64 `json:"budget_mib"`
	Measured  bool  `json:"measured"`
}

type StageHoldCreateRequest struct {
	IdempotencyKey string     `json:"idempotency_key"`
	DeadlineAt     *time.Time `json:"deadline_at"`
	BudgetMiB      int64      `json:"budget_mib"`
	Purpose        string     `json:"purpose"`
	ConfigKey      string     `json:"config_key"`
	ActorUserID    string     `json:"actor_user_id"`
}

// StageHoldClient is optional: without it holds are disabled and Open/Close behave as before.
type StageHoldClient interface {
	CreateHold(ctx context.Context, req StageHoldCreateRequest) (StageHoldView, error)
	GetHold(ctx context.Context, holdID string) (StageHoldView, error)
	ReleaseHold(ctx context.Context, holdID, actor string) (StageHoldView, error)
	ActiveHolds(ctx context.Context) ([]StageHoldView, error)
	SuggestBudget(ctx context.Context, configKey string) (StageHoldSuggestion, error)
}

func stageConfigKey(setRevisionID string, spec EnhancerSpec) string {
	return setRevisionID + "|" + spec.Mode
}

func (h *StageHold) active() bool { return h != nil && (h.State == "waiting" || h.State == "active") }

// stageBudget returns ceil(measured peak x 1.2) for the config key, or the fallback.
func (cp *StageControlPlane) stageBudget(ctx context.Context, configKey string) (int64, bool) {
	if cp.Holds != nil {
		if sug, err := cp.Holds.SuggestBudget(ctx, configKey); err == nil && sug.Measured && sug.BudgetMiB > 0 {
			return sug.BudgetMiB, true
		}
	}
	if cp.PeakBudgetMiB > 0 {
		return cp.PeakBudgetMiB, false
	}
	return stageUnmeasuredBudgetMiB, false
}

// findHeldSession returns a non-terminal session of the same project and revision
// whose hold is still open, so Open can reattach instead of starting a new stage.
func (cp *StageControlPlane) findHeldSession(ctx context.Context, orgID, projectID, setRevisionID string) (StageSession, bool, error) {
	sessions, err := cp.Store.ListActiveSessions(ctx)
	if err != nil {
		return StageSession{}, false, err
	}
	for _, s := range sessions {
		if s.OrganizationID == orgID && s.ProjectID == projectID && s.SetRevisionID == setRevisionID &&
			!stageTerminal(s.State) && s.State != StageSealing && s.Control.Hold.active() {
			return s, true, nil
		}
	}
	return StageSession{}, false, nil
}

// resolveHold creates the hold for hold_until, or adopts an administrator-created
// hold whose config key matches; it returns nil when the stage is not held.
func (cp *StageControlPlane) resolveHold(ctx context.Context, auth Authority, req StageOpenRequest, configKey string) (*StageHold, error) {
	if cp.Holds == nil {
		if req.HoldUntil != nil {
			return nil, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "GPU hold management unavailable")
		}
		return nil, nil
	}
	now := cp.now()
	if req.HoldUntil == nil {
		holds, err := cp.Holds.ActiveHolds(ctx)
		if err != nil {
			return nil, nil // adoption is best effort; the open proceeds unheld
		}
		for _, h := range holds {
			if h.open() && h.ConfigKey == configKey {
				return &StageHold{HoldID: h.HoldID, State: h.State, HoldUntil: h.DeadlineAt, ConfigKey: configKey, BudgetMiB: h.BudgetMiB, Measured: h.BudgetMeasured, CheckedAt: now}, nil
			}
		}
		return nil, nil
	}
	until := req.HoldUntil.UTC()
	if !until.After(now.Add(time.Minute)) {
		return nil, stageFieldErr(http.StatusBadRequest, "INVALID_ARGUMENT", "hold_until", "must be at least one minute in the future")
	}
	budget, measured := cp.stageBudget(ctx, configKey)
	view, err := cp.Holds.CreateHold(ctx, StageHoldCreateRequest{
		IdempotencyKey: "stage-hold-" + req.IdempotencyKey,
		DeadlineAt:     &until,
		BudgetMiB:      budget,
		Purpose:        truncate("实时片场 · "+req.ProjectID+" · "+req.SetRevisionID, 200),
		ConfigKey:      configKey,
		ActorUserID:    auth.UserID,
	})
	if err != nil {
		return nil, err
	}
	return &StageHold{HoldID: view.HoldID, State: view.State, HoldUntil: view.DeadlineAt, ConfigKey: configKey, BudgetMiB: view.BudgetMiB, Measured: measured || view.BudgetMeasured, CheckedAt: now}, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// holdEnded polls the hold at most every stageHoldCheckInterval and records its state.
// It reports true when the hold has left waiting/active and the stage must seal.
func (cp *StageControlPlane) holdEnded(ctx context.Context, s StageSession) (bool, error) {
	h := s.Control.Hold
	if h == nil || cp.Holds == nil {
		return false, nil
	}
	now := cp.now()
	if !h.active() {
		return true, nil
	}
	if now.Sub(h.CheckedAt) < stageHoldCheckInterval {
		return false, nil
	}
	view, err := cp.Holds.GetHold(ctx, h.HoldID)
	if err != nil {
		if errors.Is(err, errLeaseNotFound) {
			view = StageHoldView{HoldID: h.HoldID, State: "closed"}
		} else {
			return false, nil // transient: keep the stage, retry next tick
		}
	}
	_, _, err = cp.mutateCAS(ctx, s, func(n *StageSession) error {
		if n.Control.Hold != nil {
			n.Control.Hold.State = view.State
			n.Control.Hold.HoldUntil = view.DeadlineAt
			n.Control.Hold.CheckedAt = now
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return !view.open(), nil
}

// HTTPStageControlClient hold routes (world-stage-ue5-control /api/v1/holds).

func (c *HTTPStageControlClient) holdCall(ctx context.Context, method, path string, body any, out any) error {
	status, raw, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return mapLeaseError(status, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%w: malformed hold response", errDependency)
	}
	return nil
}

func (c *HTTPStageControlClient) CreateHold(ctx context.Context, req StageHoldCreateRequest) (StageHoldView, error) {
	var out StageHoldView
	err := c.holdCall(ctx, http.MethodPost, "/api/v1/holds", req, &out)
	if err == nil && out.HoldID == "" {
		err = fmt.Errorf("%w: hold without id", errDependency)
	}
	return out, err
}

func (c *HTTPStageControlClient) GetHold(ctx context.Context, holdID string) (StageHoldView, error) {
	var out StageHoldView
	err := c.holdCall(ctx, http.MethodGet, "/api/v1/holds/"+url.PathEscape(holdID), nil, &out)
	return out, err
}

func (c *HTTPStageControlClient) ReleaseHold(ctx context.Context, holdID, actor string) (StageHoldView, error) {
	var out StageHoldView
	err := c.holdCall(ctx, http.MethodPost, "/api/v1/holds/"+url.PathEscape(holdID)+"/release", map[string]string{"actor_user_id": actor}, &out)
	return out, err
}

func (c *HTTPStageControlClient) ActiveHolds(ctx context.Context) ([]StageHoldView, error) {
	var out struct {
		Holds []StageHoldView `json:"holds"`
	}
	err := c.holdCall(ctx, http.MethodGet, "/api/v1/holds?state="+url.QueryEscape("waiting,active"), nil, &out)
	return out.Holds, err
}

func (c *HTTPStageControlClient) SuggestBudget(ctx context.Context, configKey string) (StageHoldSuggestion, error) {
	var out StageHoldSuggestion
	err := c.holdCall(ctx, http.MethodGet, "/api/v1/holds/suggest?config_key="+url.QueryEscape(configKey), nil, &out)
	return out, err
}

var _ StageHoldClient = (*HTTPStageControlClient)(nil)
