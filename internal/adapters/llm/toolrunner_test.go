package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/siro33950/knowbrew/internal/adapters/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

var testKnowledgeTypes = []string{
	"definition", "property", "relation", "principle", "constraint", "decision", "intent", "preference",
}

func TestDecodeToolArgumentsAcceptsOpenAIStringAndOllamaObject(t *testing.T) {
	for _, raw := range []string{
		`"{\"feedstock_id\":\"feedstock-1\"}"`,
		`{"feedstock_id":"feedstock-1"}`,
	} {
		var values map[string]any
		if err := decodeToolArguments(json.RawMessage(raw), &values); err != nil {
			t.Fatal(err)
		}
		if values["feedstock_id"] != "feedstock-1" {
			t.Fatalf("arguments = %#v", values)
		}
	}
}

func TestCommandForToolMapsFeedstockWorkflow(t *testing.T) {
	command, err := commandForTool(
		"/bin/knowbrew", "feedstock_context", map[string]any{"feedstock_id": "fs-1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/bin/knowbrew", "feedstock", "context", "fs-1"}
	if !reflect.DeepEqual(command, want) {
		t.Fatalf("command = %#v, want %#v", command, want)
	}
}

func TestToolSchemasExposeTaskSpecificOperations(t *testing.T) {
	drawSchemas := schemaNames(toolSchemas(TaskDraw, testKnowledgeTypes))
	if !reflect.DeepEqual(drawSchemas, []string{"feedstock_context"}) {
		t.Fatalf("draw schemas = %#v", drawSchemas)
	}
	for _, task := range []Task{
		TaskExtract, TaskBrew, TaskBrewGroup, TaskBrewCompare, TaskBrewRelate,
	} {
		if schemas := schemaNames(toolSchemas(task, testKnowledgeTypes)); len(schemas) != 0 {
			t.Fatalf("%s schemas = %#v, want no tools", task, schemas)
		}
	}
	for _, task := range []Task{TaskDistillSelect, TaskDistillGenerate} {
		if schemas := schemaNames(toolSchemas(task, testKnowledgeTypes)); len(schemas) != 0 {
			t.Fatalf("%s schemas = %#v, want no tools", task, schemas)
		}
		encoded, err := json.Marshal(resultSchema(task, nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), `"knowledge_references"`) ||
			strings.Contains(string(encoded), `"knowledge_ids"`) {
			t.Fatalf("%s result schema exposes the wrong reference field: %s", task, encoded)
		}
	}
	encoded, err := json.Marshal(resultSchema(TaskBrew, testKnowledgeTypes, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"actions"`) || !strings.Contains(string(encoded), `"discard"`) {
		t.Fatalf("brew result schema = %s", encoded)
	}

	drawResult := resultSchema(TaskDraw, []string{"observation", "guideline"}, nil)
	properties := drawResult["properties"].(map[string]any)
	items := properties["types"].(map[string]any)["items"].(map[string]any)
	if got := items["enum"]; !reflect.DeepEqual(got, []string{"observation", "guideline"}) {
		t.Fatalf("type enum = %#v", got)
	}
	if properties["summary"] == nil {
		t.Fatalf("draw schema does not expose summary: %#v", properties)
	}
	if got := drawResult["required"]; !reflect.DeepEqual(got, []string{"summary", "types"}) {
		t.Fatalf("draw required = %#v", got)
	}
	for _, removed := range []string{"assertions", "subjects", "speech_acts", "topics", "new_subjects"} {
		if properties[removed] != nil {
			t.Fatalf("draw schema exposes %q", removed)
		}
	}

	brewResult := resultSchema(TaskBrew, nil, nil)
	brewRequired := brewResult["required"].([]string)
	brewProperties := brewResult["properties"].(map[string]any)
	if !reflect.DeepEqual(brewRequired, []string{"actions"}) || brewProperties["actions"] == nil {
		t.Fatalf("brew result schema = %#v", brewResult)
	}
	brewPrompt := toolSystemPrompt(TaskBrew)
	for _, required := range []string{"Organize every supplied", "exactly one action", "Never call tools"} {
		if !strings.Contains(brewPrompt, required) {
			t.Fatalf("brew system prompt does not contain %q: %s", required, brewPrompt)
		}
	}

	encodedActions, err := json.Marshal(brewResult)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encodedActions)
	for _, field := range []string{"actions", "knowledge_id", "resolution", "knowledge_ids"} {
		if !strings.Contains(text, `"`+field+`"`) {
			t.Fatalf("action schema missing %q: %s", field, text)
		}
	}
	for _, kind := range []string{"discard", "new", "equivalent", "complements", "conflicts"} {
		if !strings.Contains(text, `"`+kind+`"`) {
			t.Fatalf("action schema missing resolution %q: %s", kind, text)
		}
	}
	for _, forbidden := range []string{"verification", "corrected_assertion", "assertion_id"} {
		if strings.Contains(text, `"`+forbidden+`"`) {
			t.Fatalf("structured decision exposes %q", forbidden)
		}
	}
}

func TestBrewPhaseSchemasSeparateGroupingComparisonAndRelation(t *testing.T) {
	groupData, err := json.Marshal(resultSchema(
		TaskBrewGroup, testKnowledgeTypes, []string{"kn-first", "kn-second"},
	))
	if err != nil {
		t.Fatal(err)
	}
	group := string(groupData)
	for _, required := range []string{"groups", "knowledge_ids", "uniqueItems", "kn-first", "kn-second"} {
		if !strings.Contains(group, `"`+required+`"`) {
			t.Fatalf("group schema missing %q: %s", required, group)
		}
	}
	if strings.Contains(group, `"actions"`) || strings.Contains(group, `"resolution"`) {
		t.Fatalf("group schema exposes persistence actions: %s", group)
	}

	comparisonData, err := json.Marshal(resultSchema(TaskBrewCompare, testKnowledgeTypes, nil))
	if err != nil {
		t.Fatal(err)
	}
	comparison := string(comparisonData)
	for _, required := range []string{"judgment", "different", "same", "partial", "opposed", "invalid", "draft"} {
		if !strings.Contains(comparison, `"`+required+`"`) {
			t.Fatalf("comparison schema missing %q: %s", required, comparison)
		}
	}
	for _, forbidden := range []string{"target_id", "knowledge_ids", "actions", "status"} {
		if strings.Contains(comparison, `"`+forbidden+`"`) {
			t.Fatalf("comparison schema exposes %q: %s", forbidden, comparison)
		}
	}

	relationData, err := json.Marshal(resultSchema(
		TaskBrewRelate, testKnowledgeTypes, []string{"kn-candidate-a", "kn-candidate-b"},
	))
	if err != nil {
		t.Fatal(err)
	}
	relation := string(relationData)
	for _, required := range []string{"judgment", "target_id", "kn-candidate-a", "kn-candidate-b"} {
		if !strings.Contains(relation, `"`+required+`"`) {
			t.Fatalf("relation schema missing %q: %s", required, relation)
		}
	}
	for _, forbidden := range []string{"knowledge_ids", "actions", "status", "feedstocks", "supersedes", "kn-conclusion"} {
		if strings.Contains(relation, `"`+forbidden+`"`) {
			t.Fatalf("relation schema exposes %q: %s", forbidden, relation)
		}
	}
}

func TestBrewPhaseTasksExposeNoToolsAndStateDomainConstraints(t *testing.T) {
	for _, task := range []Task{TaskBrewGroup, TaskBrewCompare, TaskBrewRelate} {
		if schemas := schemaNames(toolSchemas(task, testKnowledgeTypes)); len(schemas) != 0 {
			t.Fatalf("%s schemas = %#v, want no tools", task, schemas)
		}
		if allowed := claudeAllowedTools("/bin/knowbrew", task); len(allowed) != 0 {
			t.Fatalf("%s permissions = %#v, want no tools", task, allowed)
		}
	}
	for _, task := range []Task{TaskBrewCompare, TaskBrewRelate} {
		prompt := toolSystemPrompt(task)
		for _, required := range []string{"itself", "share a source feedstock", "Never call tools"} {
			if !strings.Contains(prompt, required) {
				t.Fatalf("%s system prompt does not contain %q: %s", task, required, prompt)
			}
		}
	}
}

func TestInvocationEnvironmentReplacesAllInvocationScope(t *testing.T) {
	base := []string{
		"PATH=/bin",
		config.ConfigEnvironment + "=/stale/config.toml",
		config.InvocationFeedstockEnvironment + "=stale-feedstock",
		config.InvocationIDEnvironment + "=stale-invocation",
		config.InvocationTaskEnvironment + "=draw",
	}
	environment := invocationEnvironment(
		base, "/current/config.toml", "feedstock-1", "invocation-1", TaskBrew,
	)
	for _, test := range []struct{ key, want string }{
		{config.ConfigEnvironment, "/current/config.toml"},
		{config.InvocationFeedstockEnvironment, "feedstock-1"},
		{config.InvocationIDEnvironment, "invocation-1"},
		{config.InvocationTaskEnvironment, "brew"},
	} {
		var matches []string
		for _, entry := range environment {
			if strings.HasPrefix(entry, test.key+"=") {
				matches = append(matches, entry)
			}
		}
		if !reflect.DeepEqual(matches, []string{test.key + "=" + test.want}) {
			t.Fatalf("%s entries = %#v", test.key, matches)
		}
	}
}

func TestToolRunnerUsesTaskSpecificAPIModelAndEffort(t *testing.T) {
	var models, efforts []string
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		models = append(models, body["model"].(string))
		efforts = append(efforts, body["reasoning_effort"].(string))
		return jsonResponse(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`), nil
	})
	runner := NewToolRunner(config.Config{LLM: config.LLM{
		Backend: "api", DrawDraftModel: "draw-fast", DrawExtractModel: "extract-quality",
		BrewModel: "brew-quality", DistillModel: "distill-quality",
		DrawDraftEffort: "low", DrawExtractEffort: "medium", BrewEffort: "high",
		DistillEffort: "max",
	}}, "/bin/knowbrew", t.TempDir(), nil)
	runner.Client = &http.Client{Transport: transport}
	for _, task := range []Task{
		TaskDraw, TaskExtract, TaskBrew, TaskBrewGroup, TaskBrewCompare, TaskBrewRelate,
		TaskDistillSelect, TaskDistillGenerate,
	} {
		if _, _, err := runner.complete(context.Background(), task, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(models, []string{
		"draw-fast", "extract-quality", "brew-quality", "brew-quality", "brew-quality", "brew-quality",
		"distill-quality", "distill-quality",
	}) || !reflect.DeepEqual(efforts, []string{
		"low", "medium", "high", "high", "high", "high", "max", "max",
	}) {
		t.Fatalf("models = %#v, efforts = %#v", models, efforts)
	}
}

func TestToolRunnerOmitsEffortWhenEmptyAndForOllama(t *testing.T) {
	for _, test := range []struct {
		backend, effort, response string
	}{
		{"api", "", `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`},
		{"ollama", "low", `{"message":{"role":"assistant","content":"ok"}}`},
	} {
		transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var body map[string]any
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				return nil, err
			}
			if _, exists := body["reasoning_effort"]; exists {
				t.Fatalf("%s request contains reasoning_effort: %#v", test.backend, body)
			}
			return jsonResponse(test.response), nil
		})
		runner := NewToolRunner(config.Config{LLM: config.LLM{
			Backend: test.backend, DrawDraftModel: "draw", BrewModel: "brew",
			DrawDraftEffort: test.effort,
		}}, "/bin/knowbrew", t.TempDir(), nil)
		runner.Client = &http.Client{Transport: transport}
		if _, _, err := runner.complete(context.Background(), TaskDraw, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestToolRunnerStreamsCommandOutputOnlyWhenVerbose(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "knowbrew")
	writeExecutable(t, binary, "#!/bin/sh\necho 'tool result marker'\n")
	for _, verbose := range []bool{false, true} {
		rounds := 0
		transport := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			rounds++
			if rounds == 1 {
				return jsonResponse(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"read-1","type":"function","function":{"name":"feedstock_context","arguments":{"feedstock_id":"feedstock-1"}}}]}}]}`), nil
			}
			return jsonResponse(`{"choices":[{"message":{"role":"assistant","content":"{\"summary\":\"summary\",\"types\":[]}"}}]}`), nil
		})
		root := t.TempDir()
		var progress bytes.Buffer
		runner := NewToolRunner(config.Config{
			Root: root, Path: filepath.Join(root, "config.toml"),
			LLM: config.LLM{Backend: "api", DrawDraftModel: "draw", Timeout: "5s"},
		}, binary, root, &progress, verbose)
		runner.Client = &http.Client{Transport: transport}
		_, err := runner.RunWithUsage(context.Background(), TaskDraw, "feedstock-1", "draw")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(progress.String(), "tool result marker"); got != verbose {
			t.Fatalf("verbose=%v progress=%q", verbose, progress.String())
		}
	}
}

func TestToolRunnerReturnsDraftWithoutMutationCommand(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(t.TempDir(), "knowbrew")
	capturePath := filepath.Join(t.TempDir(), "commands.txt")
	writeExecutable(t, binary, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CAPTURE_PATH\"\n")
	t.Setenv("CAPTURE_PATH", capturePath)
	rounds := 0
	transport := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		rounds++
		return jsonResponse(`{"choices":[{"message":{"role":"assistant","content":"{\"summary\":\"summary\",\"types\":[\"property\"]}"}}]}`), nil
	})
	runner := NewToolRunner(config.Config{
		Root: root, Path: filepath.Join(root, "config.toml"),
		LLM: config.LLM{Backend: "api", DrawDraftModel: "draw", Timeout: "5s"},
	}, binary, root, nil)
	runner.Client = &http.Client{Transport: transport}
	result, err := runner.Run(context.Background(), TaskDraw, "feedstock-1", "draw")
	if err != nil {
		t.Fatal(err)
	}
	if rounds != 1 {
		t.Fatalf("rounds = %d", rounds)
	}
	if string(result.Output) != `{"summary":"summary","types":["property"]}` {
		t.Fatalf("result = %s", result.Output)
	}
	if _, err := os.Stat(capturePath); !os.IsNotExist(err) {
		t.Fatalf("mutation command was executed: %v", err)
	}
}

func TestToolRunnerCanLoadContextOnceBeforeDrawing(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(t.TempDir(), "knowbrew")
	capturePath := filepath.Join(t.TempDir(), "commands.txt")
	writeExecutable(t, binary, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CAPTURE_PATH\"\nif [ \"$2\" = context ]; then printf '%s\\n' '{\"target_offset\":0,\"turns\":[]}'; fi\n")
	t.Setenv("CAPTURE_PATH", capturePath)
	rounds := 0
	transport := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		rounds++
		if rounds == 1 {
			return jsonResponse(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"read-1","type":"function","function":{"name":"feedstock_context","arguments":{"feedstock_id":"feedstock-1"}}}]}}]}`), nil
		}
		return jsonResponse(`{"choices":[{"message":{"role":"assistant","content":"{\"types\":[]}"}}]}`), nil
	})
	runner := NewToolRunner(config.Config{
		Root: root, Path: filepath.Join(root, "config.toml"),
		LLM: config.LLM{Backend: "api", DrawDraftModel: "draw", Timeout: "5s"},
	}, binary, root, nil)
	runner.Client = &http.Client{Transport: transport}
	if _, err := runner.RunWithUsage(context.Background(), TaskDraw, "feedstock-1", "classify"); err != nil {
		t.Fatal(err)
	}
	if rounds != 2 {
		t.Fatalf("rounds = %d, want 2", rounds)
	}
	data, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatal(err)
	}
	commands := string(data)
	if !strings.Contains(commands, "feedstock context feedstock-1") ||
		strings.Contains(commands, "feedstock draft") {
		t.Fatalf("commands = %q", commands)
	}
}

func TestToolRunnerRejectsReadToolForDraw(t *testing.T) {
	transport := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"read-1","type":"function","function":{"name":"knowledge_show","arguments":{"knowledge_ids":["kn-1"]}}}]}}]}`), nil
	})
	root := t.TempDir()
	runner := NewToolRunner(config.Config{
		Root: root, Path: filepath.Join(root, "config.toml"),
		LLM: config.LLM{Backend: "api", DrawDraftModel: "draw", Timeout: "5s"},
	}, "/bin/knowbrew", root, nil)
	runner.Client = &http.Client{Transport: transport}
	_, err := runner.Run(context.Background(), TaskDraw, "feedstock-1", "classify")
	if err == nil || !strings.Contains(err.Error(), `tool "knowledge_show" is not allowed for draw`) {
		t.Fatalf("error = %v", err)
	}
}

func schemaNames(definitions []map[string]any) []string {
	result := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		function := definition["function"].(map[string]any)
		result = append(result, function["name"].(string))
	}
	return result
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func jsonResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
