package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// OpenAI structured output rejects these array keywords and fails the whole
// call with invalid_json_schema. No test exercises a schema against a real
// backend, so this list is the only place the rejection can surface before a
// run against real data.
func TestResultSchemasOmitKeywordsStructuredOutputRejects(t *testing.T) {
	rejected := []string{"uniqueItems", "minItems", "maxItems"}
	for _, task := range []Task{
		TaskDraw, TaskExtract, TaskBrewGroup, TaskBrewCompare, TaskBrewRelate,
		TaskDistillSelect, TaskDistillGenerate,
	} {
		encoded, err := json.Marshal(resultSchema(
			task, testKnowledgeTypes, []string{"kn-first", "kn-second"},
		))
		if err != nil {
			t.Fatal(err)
		}
		for _, keyword := range rejected {
			if strings.Contains(string(encoded), `"`+keyword+`"`) {
				t.Fatalf("%s result schema uses %q: %s", task, keyword, encoded)
			}
		}
	}
}
