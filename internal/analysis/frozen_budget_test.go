package analysis

import (
	"encoding/json"
	"testing"
)

type frozenStep interface {
	Validate() error
	Digest() string
}

func checkFrozenLimit[T frozenStep](t *testing.T, value T, set func(*T, string)) {
	t.Helper()
	original := value.Digest()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(encoded, &fields) != nil || fields["budget_limit"] == nil {
		t.Fatal("historical fixture missing")
	}
	var restored T
	if json.Unmarshal(encoded, &restored) != nil || restored.Digest() != original || restored.Validate() != nil {
		t.Fatal("historical identity changed")
	}
	set(&value, "")
	if value.Validate() != nil || value.Digest() == original {
		t.Fatal("new request requires legacy limit")
	}
	encoded, err = json.Marshal(value)
	fields = nil
	if err != nil || json.Unmarshal(encoded, &fields) != nil || fields["budget_limit"] != nil {
		t.Fatal("new request serialized a limit")
	}
	set(&value, "-1")
	if value.Validate() == nil {
		t.Fatal("malformed historical limit accepted")
	}
}

func TestFrozenStepsWithoutLimitsPreserveHistoricalRecords(t *testing.T) {
	step, _, _ := executorFixture(t)
	_, _, a, p, r := learningFixture(t)
	checkFrozenLimit(t, step.Request, func(f *FrozenRequest, v string) { f.BudgetLimit = v })
	checkFrozenLimit(t, a.Request, func(f *AssociationRequest, v string) { f.BudgetLimit = v })
	checkFrozenLimit(t, p[0].Request, func(f *PromptRequest, v string) { f.BudgetLimit = v })
	checkFrozenLimit(t, r[0].Request, func(f *ResultRequest, v string) { f.BudgetLimit = v })
}
