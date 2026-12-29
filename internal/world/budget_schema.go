package world

import (
	"slices"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Compile independent copies so dashboard quote fields never alter execution schemas. Status
// lookups still require their original task, operation or commit identifier.
var budgetSchemas = sync.OnceValues(func() (map[string]*jsonschema.Schema, error) {
	out := map[string]*jsonschema.Schema{}
	for _, tool := range allEmbeddedMCPTools() {
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		c.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) {
			re, err := regexp2.Compile(pattern, regexp2.ECMAScript)
			if err != nil {
				return nil, err
			}
			re.MatchTimeout = 100 * time.Millisecond
			return schemaRegexp{re}, nil
		})
		optionalQuoteKeys(tool.Name, tool.InputSchema)
		if tool.Name == "world.stage.record_take" {
			// The dashboard records the latest N frames without fixing an absolute start.
			props := tool.InputSchema["properties"].(map[string]any)
			props["frame_count"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 24 * 60 * 10}
		}
		id := "urn:world:budget:" + tool.Name
		if err := c.AddResource(id, tool.InputSchema); err != nil {
			return nil, err
		}
		compiled, err := c.Compile(id)
		if err != nil {
			return nil, err
		}
		out[tool.Name] = compiled
	}
	return out, nil
})

func optionalQuoteKeys(name string, schema map[string]any) {
	variants, _ := schema["oneOf"].([]any)
	for _, variant := range variants {
		optionalQuoteKeys(name, variant.(map[string]any))
	}
	required, ok := schema["required"].([]any)
	if !ok {
		return
	}
	props, _ := schema["properties"].(map[string]any)
	mode, _ := props["mode"].(map[string]any)
	schema["required"] = slices.DeleteFunc(required, func(field any) bool {
		switch field {
		case "idempotency_key":
			return true
		case "retry_id":
			return name == "world.analyze" && mode["const"] == "retry"
		case "task_id":
			return name == "world.analyze" && mode["const"] == "submit"
		case "operation_id":
			return name == "world.draft" && (mode["const"] == "trash" || mode["const"] == "restore")
		case "commit_id":
			return name == "world.register" || name == "world.review_append" || name == "world.draft" && (mode["const"] == "create" || mode["const"] == "commit")
		}
		return false
	})
}

// A failing oneOf can include errors from unrelated modes. Derive the
// missing field from the selected variant without returning user values.
var quoteModeFields = sync.OnceValue(func() map[string]map[string][]string {
	result := map[string]map[string][]string{}
	for _, t := range allEmbeddedMCPTools() {
		if t.Name != "world.analyze" && t.Name != "world.draft" {
			continue
		}
		optionalQuoteKeys(t.Name, t.InputSchema)
		modes := map[string][]string{}
		for _, raw := range t.InputSchema["oneOf"].([]any) {
			v := raw.(map[string]any)
			props := v["properties"].(map[string]any)
			mode := props["mode"].(map[string]any)["const"].(string)
			for _, field := range v["required"].([]any) {
				modes[mode] = append(modes[mode], field.(string))
			}
		}
		result[t.Name] = modes
	}
	return result
})
