package brew

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/siro33950/knowbrew/internal/application/agent"
	"github.com/siro33950/knowbrew/internal/domain"
)

type queuedPhaseRunner struct {
	mu      sync.Mutex
	outputs map[agent.Task][]json.RawMessage
	calls   []agent.Task
	prompts []string
}

type reevaluationRunner struct {
	first,
	second,
	target string
	secondCalls int
	mu          sync.Mutex
}

type currentHeadCandidateFinder struct{}

func (currentHeadCandidateFinder) FindCandidates(
	_ context.Context,
	_, _ string,
	_ int,
	allowed []string,
) ([]string, error) {
	if len(allowed) == 0 {
		return nil, nil
	}
	return []string{allowed[0]}, nil
}

func (runner *reevaluationRunner) Run(
	_ context.Context,
	task agent.Task,
	key,
	_ string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		return agent.RunResult{Output: json.RawMessage(fmt.Sprintf(
			`{"groups":[{"knowledge_ids":[%q]},{"knowledge_ids":[%q]}]}`,
			runner.first, runner.second,
		))}, nil
	case agent.TaskBrewRelate:
		if key == runner.first {
			return agent.RunResult{Output: json.RawMessage(fmt.Sprintf(
				`{"judgment":{"kind":"partial","target_id":%q,"draft":{"type":"property","subject":"knowbrew","statement":"Merged first fact.","rationale":""}}}`,
				runner.target,
			))}, nil
		}
		if key == runner.second {
			runner.mu.Lock()
			runner.secondCalls++
			call := runner.secondCalls
			runner.mu.Unlock()
			if call == 1 {
				return agent.RunResult{Output: json.RawMessage(fmt.Sprintf(
					`{"judgment":{"kind":"same","target_id":%q,"draft":null}}`, runner.target,
				))}, nil
			}
			return agent.RunResult{Output: json.RawMessage(
				`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
			)}, nil
		}
	}
	return agent.RunResult{}, fmt.Errorf("unexpected task %s for %s", task, key)
}

type invalidDomainPlanRunner struct {
	first,
	second string
}

func (runner invalidDomainPlanRunner) Run(
	_ context.Context,
	task agent.Task,
	_, _ string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		return agent.RunResult{Output: json.RawMessage(fmt.Sprintf(
			`{"groups":[{"knowledge_ids":[%q,%q]}]}`,
			runner.first, runner.second,
		))}, nil
	case agent.TaskBrewCompare:
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"partial","draft":{"type":"property","subject":"knowbrew","statement":"   ","rationale":""}}}`,
		)}, nil
	case agent.TaskBrewRelate:
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func (runner *queuedPhaseRunner) Run(
	_ context.Context,
	task agent.Task,
	_, prompt string,
) (agent.RunResult, error) {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.calls = append(runner.calls, task)
	runner.prompts = append(runner.prompts, prompt)
	outputs := runner.outputs[task]
	if len(outputs) == 0 {
		return agent.RunResult{}, fmt.Errorf("no output for %s", task)
	}
	runner.outputs[task] = outputs[1:]
	return agent.RunResult{Output: outputs[0]}, nil
}

func TestPhase1RequiresACompletePartitionAndRestoresStableOrder(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	inputs := []domain.KnowledgeRecord{
		phaseTestRecord("kn-first", "First.", "fs-first", base),
		phaseTestRecord("kn-second", "Second.", "fs-second", base.Add(time.Minute)),
		phaseTestRecord("kn-third", "Third.", "fs-third", base.Add(2*time.Minute)),
	}
	digests := map[string]string{"kn-first": "a", "kn-second": "b", "kn-third": "c"}
	for _, test := range []struct {
		name   string
		output string
		want   string
	}{
		{name: "unknown", output: `{"groups":[{"knowledge_ids":["kn-first","kn-unknown"]}]}`, want: "unknown input"},
		{name: "duplicate", output: `{"groups":[{"knowledge_ids":["kn-first"]},{"knowledge_ids":["kn-first","kn-second","kn-third"]}]}`, want: "repeats input"},
		{name: "missing", output: `{"groups":[{"knowledge_ids":["kn-first","kn-second"]}]}`, want: "omits input"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
				agent.TaskBrewGroup: {json.RawMessage(test.output)},
			}}
			_, _, err := partitionBatch(context.Background(), runner, promptResources{}, inputs, digests)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v", err)
			}
		})
	}

	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
		agent.TaskBrewGroup: {json.RawMessage(
			`{"groups":[{"knowledge_ids":["kn-third"]},{"knowledge_ids":["kn-second","kn-first"]}]}`,
		)},
	}}
	groups, _, err := partitionBatch(context.Background(), runner, promptResources{}, inputs, digests)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].StableKey != "kn-first" || groups[1].StableKey != "kn-third" {
		t.Fatalf("groups = %#v", groups)
	}
	if got := []string{groups[0].Inputs[0].Knowledge.ID, groups[0].Inputs[1].Knowledge.ID}; !slices.Equal(got, []string{"kn-first", "kn-second"}) {
		t.Fatalf("members = %#v", got)
	}
}

func TestPhase2StopsAtFirstNonDifferentConclusionAndMapsEveryInput(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	inputs := []domain.KnowledgeRecord{
		phaseTestRecord("kn-first", "First.", "fs-first", base),
		phaseTestRecord("kn-second", "Second.", "fs-second", base.Add(time.Minute)),
		phaseTestRecord("kn-third", "Same as first.", "fs-third", base.Add(2*time.Minute)),
	}
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
		agent.TaskBrewCompare: {
			json.RawMessage(`{"judgment":{"kind":"different","draft":null}}`),
			json.RawMessage(`{"judgment":{"kind":"same","draft":null}}`),
		},
	}}
	plan, _, err := buildPhase2Plan(context.Background(), runner, promptResources{}, semanticGroup{
		Subject: "knowbrew", StableKey: "kn-first", Inputs: inputs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Conclusions) != 2 || len(plan.BaseActions) != 3 {
		t.Fatalf("plan = %#v", plan)
	}
	third := plan.BaseActions["kn-third"].Resolution
	if third.Kind != domain.ResolutionEquivalent || !slices.Equal(third.KnowledgeIDs, []string{"kn-first"}) {
		t.Fatalf("third resolution = %#v", third)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %#v", runner.calls)
	}
}

func TestPhase2RejectsOpposedKnowledgeSharingAFeedstock(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	inputs := []domain.KnowledgeRecord{
		phaseTestRecord("kn-first", "First.", "fs-shared", base),
		phaseTestRecord("kn-second", "Second.", "fs-shared", base.Add(time.Minute)),
	}
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
		agent.TaskBrewCompare: {json.RawMessage(`{"judgment":{"kind":"opposed","draft":null}}`)},
	}}
	_, _, err := buildPhase2Plan(context.Background(), runner, promptResources{}, semanticGroup{
		Subject: "knowbrew", StableKey: "kn-first", Inputs: inputs,
	})
	if err == nil || !strings.Contains(err.Error(), "shares a source feedstock") {
		t.Fatalf("error = %v", err)
	}
}

func TestPhase3RestrictsTargetsAndOmitsCandidateOrigins(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	input := phaseTestRecord("kn-input", "Input.", "fs-input", base.Add(time.Minute))
	head := phaseTestRecord("kn-head", "Head.", "fs-head", base)
	organizedAt := base
	head.Knowledge.OrganizedAt = &organizedAt
	head.Knowledge.Supersedes = []string{"kn-private-predecessor"}
	basePlan := groupPlan{
		Group: semanticGroup{Subject: "knowbrew", StableKey: "kn-input", Inputs: []domain.KnowledgeRecord{input}},
		BaseActions: map[string]domain.OrganizationAction{"kn-input": {
			KnowledgeID: "kn-input", Resolution: domain.Resolution{Kind: domain.ResolutionNew},
		}},
		Conclusions: []phase2Conclusion{{
			ID: "kn-input", ReferenceID: "kn-input", Record: input, Members: []string{"kn-input"},
		}},
		GeneratedIDByInput: map[string]string{},
	}
	finder := &fixedCandidateFinder{results: map[string][]string{"knowbrew": {"kn-head"}}}
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
		agent.TaskBrewRelate: {json.RawMessage(
			`{"judgment":{"kind":"same","target_id":"kn-head","draft":null}}`,
		)},
	}}
	plan, _, err := evaluatePhase3(
		context.Background(), runner, finder, promptResources{}, basePlan, []domain.KnowledgeRecord{head},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Phase3) != 1 || plan.Phase3[0].Resolution.Kind != domain.ResolutionEquivalent {
		t.Fatalf("phase 3 = %#v", plan.Phase3)
	}
	prompt := runner.prompts[0]
	for _, forbidden := range []string{"fs-head", `"supersedes"`, "kn-private-predecessor"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("prompt exposes candidate origin %q", forbidden)
		}
	}
}

func TestIssue22B014InvalidPhase1PartitionLeavesWholeBatchUnorganized(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First.", time.Now().UTC(), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second.", time.Now().UTC().Add(time.Minute), false,
	)
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
		agent.TaskBrewGroup: {json.RawMessage(fmt.Sprintf(
			`{"groups":[{"knowledge_ids":[%q]}]}`,
			first.Knowledge.ID,
		))},
	}}
	summary, err := (Service{Repository: repository, Runner: runner}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsFailed != 1 || summary.SubjectsProcessed != 0 || len(summary.ChangedSubjects) != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	for _, id := range []string{first.Knowledge.ID, second.Knowledge.ID} {
		file, err := dataStore.FindKnowledge(id)
		if err != nil || file.Knowledge.OrganizedAt != nil {
			t.Fatalf("%s = %#v, error = %v", id, file.Knowledge, err)
		}
	}
}

func TestLaterGroupReevaluatesPhase3AfterEarlierStableCommitChangesTarget(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC().Add(-time.Hour)
	target := seedKnowledge(
		t, dataStore, repository, "kn-target", "knowbrew", "Existing fact.", base, true,
	)
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First addition.", base.Add(time.Minute), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Independent second fact.", base.Add(2*time.Minute), false,
	)
	runner := &reevaluationRunner{
		first: first.Knowledge.ID, second: second.Knowledge.ID, target: target.Knowledge.ID,
	}
	summary, err := (Service{
		Settings: Settings{Concurrency: 2}, Repository: repository, Runner: runner,
		Candidates: currentHeadCandidateFinder{},
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsFailed != 0 || summary.SubjectsProcessed != 1 {
		t.Fatalf("summary = %#v", summary)
	}
	runner.mu.Lock()
	secondCalls := runner.secondCalls
	runner.mu.Unlock()
	if secondCalls != 2 {
		t.Fatalf("second Phase 3 calls = %d, want reevaluation", secondCalls)
	}
	secondFile, err := dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if secondFile.Knowledge.OrganizedAt == nil || secondFile.Knowledge.SupersededBy != "" {
		t.Fatalf("second = %#v", secondFile.Knowledge)
	}
	targetFile, err := dataStore.FindKnowledge(target.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if targetFile.Knowledge.SupersededBy == "" {
		t.Fatalf("target = %#v", targetFile.Knowledge)
	}
}

func TestDomainValidationFailureRollsBackWholeSemanticGroup(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew", "other")
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First.", time.Now().UTC(), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second.", time.Now().UTC().Add(time.Minute), false,
	)
	summary, err := (Service{
		Repository: repository,
		Runner: invalidDomainPlanRunner{
			first: first.Knowledge.ID, second: second.Knowledge.ID,
		},
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsFailed != 1 || len(summary.ChangedSubjects) != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	for _, id := range []string{first.Knowledge.ID, second.Knowledge.ID} {
		file, err := dataStore.FindKnowledge(id)
		if err != nil || file.Knowledge.OrganizedAt != nil {
			t.Fatalf("%s = %#v, error = %v", id, file.Knowledge, err)
		}
	}
}

func phaseTestRecord(
	id,
	statement,
	feedstockID string,
	timestamp time.Time,
) domain.KnowledgeRecord {
	feedstock := domain.Feedstock{
		Schema: domain.SchemaVersion, ID: feedstockID, TurnID: "turn-" + id,
		Session: domain.SessionRef{ID: "session-" + id}, Timestamp: timestamp, Agent: "codex",
	}
	return domain.KnowledgeRecord{
		Knowledge: domain.Knowledge{
			ID: id, Created: timestamp, Updated: timestamp, EstablishedBy: feedstockID,
			Type: "property", Subject: "knowbrew", Feedstocks: []string{feedstockID},
			Status: domain.StatusPending,
		},
		Statement: statement, Established: feedstock,
	}
}

func TestIssue22PhaseTwoCollapsesIdenticalClaimsWithoutAnLLMCall(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	inputs := []domain.KnowledgeRecord{
		phaseTestRecord("kn-first", "Same claim.", "fs-first", base),
		phaseTestRecord("kn-second", "  same   CLAIM.  ", "fs-second", base.Add(time.Minute)),
	}
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{}}
	plan, _, err := buildPhase2Plan(context.Background(), runner, promptResources{}, semanticGroup{
		Subject: "knowbrew", StableKey: "kn-first", Inputs: inputs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("identical claims still called the LLM: %#v", runner.calls)
	}
	if len(plan.Conclusions) != 1 {
		t.Fatalf("conclusions = %#v", plan.Conclusions)
	}
	second := plan.BaseActions["kn-second"].Resolution
	if second.Kind != domain.ResolutionEquivalent ||
		!slices.Equal(second.KnowledgeIDs, []string{"kn-first"}) {
		t.Fatalf("second resolution = %#v", second)
	}
}

func TestIssue22PhaseThreeCollapsesAClaimIdenticalToAnExistingHead(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	input := phaseTestRecord("kn-input", "Existing claim.", "fs-input", base.Add(time.Minute))
	head := phaseTestRecord("kn-head", "existing claim.", "fs-head", base)
	organizedAt := base
	head.Knowledge.OrganizedAt = &organizedAt
	basePlan := groupPlan{
		Group: semanticGroup{
			Subject: "knowbrew", StableKey: "kn-input",
			Inputs: []domain.KnowledgeRecord{input},
		},
		BaseActions: map[string]domain.OrganizationAction{"kn-input": {
			KnowledgeID: "kn-input", Resolution: domain.Resolution{Kind: domain.ResolutionNew},
		}},
		Conclusions: []phase2Conclusion{{
			ID: "kn-input", ReferenceID: "kn-input", Record: input, Members: []string{"kn-input"},
		}},
		GeneratedIDByInput: map[string]string{},
	}
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{}}
	plan, _, err := evaluatePhase3(
		context.Background(), runner, nil, promptResources{}, basePlan,
		[]domain.KnowledgeRecord{head},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("an identical head still called the LLM: %#v", runner.calls)
	}
	if len(plan.Phase3) != 1 || plan.Phase3[0].Resolution.Kind != domain.ResolutionEquivalent ||
		!slices.Equal(plan.Phase3[0].Resolution.KnowledgeIDs, []string{"kn-head"}) {
		t.Fatalf("phase 3 = %#v", plan.Phase3)
	}
}

func TestIssue22MergedDraftKeepsTheSubjectTheLLMWasGiven(t *testing.T) {
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	inputs := []domain.KnowledgeRecord{
		phaseTestRecord("kn-first", "First.", "fs-first", base),
		phaseTestRecord("kn-second", "Second.", "fs-second", base.Add(time.Minute)),
	}
	runner := &queuedPhaseRunner{outputs: map[agent.Task][]json.RawMessage{
		agent.TaskBrewCompare: {json.RawMessage(
			`{"judgment":{"kind":"partial","draft":{"type":"property","subject":"somewhere-else","statement":"Merged.","rationale":""}}}`,
		)},
	}}
	plan, _, err := buildPhase2Plan(context.Background(), runner, promptResources{}, semanticGroup{
		Subject: "knowbrew", StableKey: "kn-first", Inputs: inputs,
	})
	if err != nil {
		t.Fatal(err)
	}
	draft := plan.BaseActions["kn-second"].Resolution.Draft
	if draft == nil || draft.Subject != "knowbrew" {
		t.Fatalf("merged draft = %#v", draft)
	}
}
