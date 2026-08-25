package brew

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/siro33950/knowbrew/internal/adapters/llm"
	"github.com/siro33950/knowbrew/internal/adapters/persistence/markdownstore"
	"github.com/siro33950/knowbrew/internal/adapters/runlock"
	"github.com/siro33950/knowbrew/internal/application/agent"
	"github.com/siro33950/knowbrew/internal/application/diagnostic"
	"github.com/siro33950/knowbrew/internal/application/storage"
	"github.com/siro33950/knowbrew/internal/domain"
)

type subjectRunner struct {
	mu      sync.Mutex
	outputs map[string]json.RawMessage
	prompts map[string]string
	calls   int
	active  atomic.Int32
	maximum atomic.Int32
	barrier chan struct{}
}

type fixedCandidateFinder struct {
	mu      sync.Mutex
	results map[string][]string
	allowed map[string][]string
}

type groupConcurrencyRunner struct {
	ids     []string
	active  atomic.Int32
	maximum atomic.Int32
	barrier chan struct{}
}

type crossCuttingRunner struct {
	ids       []string
	judgments map[string]json.RawMessage
}

type batchRecordingRunner struct {
	ids        []string
	mu         sync.Mutex
	groupRuns  int
	relateRuns int
	maxBatch   int
}

type listCountingRepository struct {
	Repository
	listCalls atomic.Int32
}

type incrementalCommitRunner struct {
	first,
	second string
	secondStarted chan struct{}
	releaseSecond chan struct{}
	startOnce     sync.Once
}

type phaseOrderingRunner struct {
	first,
	phaseSame,
	phasePartial,
	phaseOpposed,
	later,
	target string
	active      atomic.Int32
	maximum     atomic.Int32
	mu          sync.Mutex
	laterCalls  int
	completions []string
}

type preferredCurrentCandidateFinder struct {
	preferred string
}

type brewScenarioResult struct {
	graph       string
	maximum     int32
	laterCalls  int
	completions []string
}

func (finder preferredCurrentCandidateFinder) FindCandidates(
	_ context.Context,
	_, _ string,
	_ int,
	allowed []string,
) ([]string, error) {
	if slices.Contains(allowed, finder.preferred) {
		return []string{finder.preferred}, nil
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	current := append([]string(nil), allowed...)
	slices.Sort(current)
	return current[:1], nil
}

func (runner *phaseOrderingRunner) Run(
	_ context.Context,
	task agent.Task,
	key,
	_ string,
) (agent.RunResult, error) {
	current := runner.active.Add(1)
	defer runner.active.Add(-1)
	for {
		maximum := runner.maximum.Load()
		if current <= maximum || runner.maximum.CompareAndSwap(maximum, current) {
			break
		}
	}
	var output json.RawMessage
	var delay time.Duration
	switch task {
	case agent.TaskBrewGroup:
		output = json.RawMessage(fmt.Sprintf(
			`{"groups":[{"knowledge_ids":[%q]},{"knowledge_ids":[%q,%q,%q,%q]},{"knowledge_ids":[%q]}]}`,
			runner.first,
			"kn-phase-first", runner.phaseSame, runner.phasePartial, runner.phaseOpposed,
			runner.later,
		))
	case agent.TaskBrewCompare:
		delay = 5 * time.Millisecond
		switch key {
		case runner.phaseSame:
			output = json.RawMessage(`{"judgment":{"kind":"same","target_id":null,"draft":null}}`)
		case runner.phasePartial:
			output = json.RawMessage(
				`{"judgment":{"kind":"partial","target_id":null,"draft":{"type":"property","subject":"knowbrew","statement":"Complete phase two fact.","rationale":"Combined in phase two."}}}`,
			)
		case runner.phaseOpposed:
			output = json.RawMessage(`{"judgment":{"kind":"opposed","target_id":null,"draft":null}}`)
		default:
			return agent.RunResult{}, fmt.Errorf("unexpected Phase 2 input %s", key)
		}
	case agent.TaskBrewRelate:
		switch key {
		case runner.first:
			delay = 80 * time.Millisecond
			output = json.RawMessage(fmt.Sprintf(
				`{"judgment":{"kind":"partial","target_id":%q,"draft":{"type":"property","subject":"knowbrew","statement":"Merged existing and first facts.","rationale":"Combined in phase three."}}}`,
				runner.target,
			))
		case runner.phaseOpposed:
			delay = 20 * time.Millisecond
			output = json.RawMessage(
				`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
			)
		case runner.later:
			runner.mu.Lock()
			runner.laterCalls++
			call := runner.laterCalls
			runner.mu.Unlock()
			if call == 1 {
				delay = time.Millisecond
				output = json.RawMessage(fmt.Sprintf(
					`{"judgment":{"kind":"same","target_id":%q,"draft":null}}`, runner.target,
				))
			} else {
				output = json.RawMessage(
					`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
				)
			}
		default:
			return agent.RunResult{}, fmt.Errorf("unexpected Phase 3 conclusion %s", key)
		}
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
	time.Sleep(delay)
	runner.mu.Lock()
	runner.completions = append(runner.completions, fmt.Sprintf("%s:%s", task, key))
	runner.mu.Unlock()
	return agent.RunResult{Output: output}, nil
}

func (runner *incrementalCommitRunner) Run(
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
		if key == runner.second {
			runner.startOnce.Do(func() { close(runner.secondStarted) })
			<-runner.releaseSecond
		}
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func (repository *listCountingRepository) ListKnowledge() (
	[]KnowledgeDocument,
	[]diagnostic.Warning,
	error,
) {
	repository.listCalls.Add(1)
	return repository.Repository.ListKnowledge()
}

func (runner *batchRecordingRunner) Run(
	_ context.Context,
	task agent.Task,
	_ string,
	prompt string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		groups := make([]map[string][]string, 0)
		for _, id := range runner.ids {
			if strings.Contains(prompt, `"id": "`+id+`"`) {
				groups = append(groups, map[string][]string{"knowledge_ids": {id}})
			}
		}
		runner.mu.Lock()
		runner.groupRuns++
		runner.maxBatch = max(runner.maxBatch, len(groups))
		runner.mu.Unlock()
		output, err := json.Marshal(map[string]any{"groups": groups})
		return agent.RunResult{Output: output}, err
	case agent.TaskBrewRelate:
		runner.mu.Lock()
		runner.relateRuns++
		runner.mu.Unlock()
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func (runner crossCuttingRunner) Run(
	_ context.Context,
	task agent.Task,
	key,
	_ string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		groups := make([]map[string][]string, 0, len(runner.ids))
		for _, id := range runner.ids {
			groups = append(groups, map[string][]string{"knowledge_ids": {id}})
		}
		output, err := json.Marshal(map[string]any{"groups": groups})
		return agent.RunResult{Output: output}, err
	case agent.TaskBrewRelate:
		output, exists := runner.judgments[key]
		if !exists {
			return agent.RunResult{}, fmt.Errorf("no relation judgment for %s", key)
		}
		return agent.RunResult{Output: output}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func (runner *groupConcurrencyRunner) Run(
	_ context.Context,
	task agent.Task,
	_, _ string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		groups := make([]map[string][]string, 0, len(runner.ids))
		for _, id := range runner.ids {
			groups = append(groups, map[string][]string{"knowledge_ids": {id}})
		}
		output, err := json.Marshal(map[string]any{"groups": groups})
		return agent.RunResult{Output: output}, err
	case agent.TaskBrewRelate:
		current := runner.active.Add(1)
		defer runner.active.Add(-1)
		for {
			maximum := runner.maximum.Load()
			if current <= maximum || runner.maximum.CompareAndSwap(maximum, current) {
				break
			}
		}
		<-runner.barrier
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func (finder *fixedCandidateFinder) FindCandidates(
	_ context.Context,
	subject,
	_ string,
	_ int,
	allowed []string,
) ([]string, error) {
	finder.mu.Lock()
	defer finder.mu.Unlock()
	if finder.allowed == nil {
		finder.allowed = make(map[string][]string)
	}
	finder.allowed[subject] = append([]string(nil), allowed...)
	result := make([]string, 0, len(finder.results[subject]))
	for _, id := range finder.results[subject] {
		if slices.Contains(allowed, id) {
			result = append(result, id)
		}
	}
	return result, nil
}

type recordingSearchIndex struct {
	calls int
	errs  []error
}

func (index *recordingSearchIndex) Sync(context.Context) ([]diagnostic.Warning, error) {
	index.calls++
	if index.calls <= len(index.errs) {
		return nil, index.errs[index.calls-1]
	}
	return nil, nil
}

func (runner *subjectRunner) Run(
	_ context.Context,
	task llm.Task,
	key,
	prompt string,
) (llm.RunResult, error) {
	current := runner.active.Add(1)
	defer runner.active.Add(-1)
	for {
		maximum := runner.maximum.Load()
		if current <= maximum || runner.maximum.CompareAndSwap(maximum, current) {
			break
		}
	}
	if runner.barrier != nil {
		<-runner.barrier
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	subject := ""
	for candidate := range runner.outputs {
		if strings.Contains(prompt, `"subject": "`+candidate+`"`) {
			subject = candidate
			break
		}
	}
	if subject == "" {
		return llm.RunResult{}, fmt.Errorf("task %s key %s has no scripted subject", task, key)
	}
	runner.calls++
	if runner.prompts == nil {
		runner.prompts = make(map[string]string)
	}
	runner.prompts[subject] = prompt
	var scripted struct {
		Actions []domain.OrganizationAction `json:"actions"`
	}
	if err := json.Unmarshal(runner.outputs[subject], &scripted); err != nil {
		return llm.RunResult{}, err
	}
	switch task {
	case llm.TaskBrewGroup:
		groups := make([]map[string][]string, 0, len(scripted.Actions))
		for _, action := range scripted.Actions {
			groups = append(groups, map[string][]string{"knowledge_ids": {action.KnowledgeID}})
		}
		output, err := json.Marshal(map[string]any{"groups": groups})
		return llm.RunResult{Output: output}, err
	case llm.TaskBrewCompare:
		return llm.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","draft":null}}`,
		)}, nil
	case llm.TaskBrewRelate:
		for _, action := range scripted.Actions {
			if action.KnowledgeID != key {
				continue
			}
			judgment := phaseJudgment{Draft: action.Resolution.Draft}
			switch action.Resolution.Kind {
			case domain.ResolutionNew:
				judgment.Kind = phaseDifferent
			case domain.ResolutionDiscard:
				judgment.Kind = phaseInvalid
			case domain.ResolutionEquivalent:
				judgment.Kind = phaseSame
			case domain.ResolutionComplements:
				judgment.Kind = phasePartial
			case domain.ResolutionConflicts:
				judgment.Kind = phaseOpposed
			}
			if len(action.Resolution.KnowledgeIDs) == 1 {
				target := action.Resolution.KnowledgeIDs[0]
				judgment.TargetID = &target
			}
			output, err := json.Marshal(map[string]any{"judgment": judgment})
			return llm.RunResult{Output: output}, err
		}
		return llm.RunResult{}, fmt.Errorf("task %s key %s has no scripted action", task, key)
	default:
		return llm.RunResult{}, fmt.Errorf("task = %s", task)
	}
}

func TestB012SubjectlessKnowledgeIsNotSelected(t *testing.T) {
	documents := []KnowledgeDocument{
		{Knowledge: domain.Knowledge{ID: "kn-subjectless"}},
		{Knowledge: domain.Knowledge{ID: "kn-subject", Subject: "knowbrew"}},
	}
	masters := []domain.MasterEntry{{Name: "knowbrew"}}
	got, warnings := partitionDefinedSubjects(documents, masters)
	if len(got) != 1 || got[0] != "knowbrew" {
		t.Fatalf("subjects = %#v", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %#v", warnings)
	}
}

func TestIssue22BrewSkipsSubjectsMissingFromMastersWithoutSpendingAPhase(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew", "retired")
	base := time.Now().UTC()
	kept := seedKnowledge(
		t, dataStore, repository, "kn-kept", "knowbrew", "Kept fact.", base, false,
	)
	skipped := seedKnowledge(
		t, dataStore, repository, "kn-skipped", "retired", "Retired fact.",
		base.Add(time.Minute), false,
	)
	if err := os.Remove(filepath.Join(root, "masters", "subjects", "retired.md")); err != nil {
		t.Fatal(err)
	}
	runner := &batchRecordingRunner{ids: []string{kept.Knowledge.ID}}
	summary, err := (Service{Repository: repository, Runner: runner}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsSelected != 1 || summary.SubjectsFailed != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	var reported bool
	for _, warning := range summary.Warnings {
		if warning.Path == "retired" &&
			strings.Contains(warning.Reason, "not defined in masters/subjects") &&
			strings.Contains(warning.Reason, "1 unorganized Knowledge skipped") {
			reported = true
		}
	}
	if !reported {
		t.Fatalf("warnings = %#v", summary.Warnings)
	}
	retained, err := dataStore.FindKnowledge(skipped.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retained.Knowledge.OrganizedAt != nil ||
		domain.MasterName(retained.Knowledge.Subject) != "retired" {
		t.Fatalf("skipped input = %#v", retained.Knowledge)
	}
	organized, err := dataStore.FindKnowledge(kept.Knowledge.ID)
	if err != nil || organized.Knowledge.OrganizedAt == nil {
		t.Fatalf("kept input = %#v, error = %v", organized.Knowledge, err)
	}
}

func TestBrewStopsBeforeProcessingWhenInitialSearchIndexSyncFails(t *testing.T) {
	dataStore, repository := newBrewStore(t, t.TempDir(), "knowbrew")
	input := seedKnowledge(
		t, dataStore, repository, "kn-input", "knowbrew", "Draft fact.", time.Now().UTC(), false,
	)
	runner := &subjectRunner{outputs: map[string]json.RawMessage{
		"knowbrew": newActionOutput(input.Knowledge.ID),
	}}
	index := &recordingSearchIndex{errs: []error{errors.New("index unavailable")}}
	service := Service{Repository: repository, Runner: runner, SearchIndex: index}

	_, err := service.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "synchronize search index before brew") {
		t.Fatalf("brew error = %v", err)
	}
	if index.calls != 1 {
		t.Fatalf("search index sync calls = %d, want 1", index.calls)
	}
	if runner.calls != 0 {
		t.Fatalf("runner calls = %d, want 0", runner.calls)
	}
}

func TestBrewSynchronizesSearchIndexBeforeProcessingAndWarnsOnFinalFailure(t *testing.T) {
	dataStore, repository := newBrewStore(t, t.TempDir(), "knowbrew")
	input := seedKnowledge(
		t, dataStore, repository, "kn-input", "knowbrew", "Draft fact.", time.Now().UTC(), false,
	)
	runner := &subjectRunner{outputs: map[string]json.RawMessage{
		"knowbrew": newActionOutput(input.Knowledge.ID),
	}}
	index := &recordingSearchIndex{errs: []error{nil, errors.New("index unavailable")}}
	service := Service{Repository: repository, SearchIndex: index}
	service.Runner = runner

	summary, err := service.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if index.calls != 2 {
		t.Fatalf("search index sync calls = %d, want 2", index.calls)
	}
	if len(summary.Warnings) != 1 ||
		!strings.Contains(summary.Warnings[0].Message, "index unavailable") {
		t.Fatalf("summary warnings = %#v", summary.Warnings)
	}
}

func TestB018B026B024BrewUsesStoredKnowledgeAndReportsChangedSubject(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	input := seedKnowledge(t, dataStore, repository, "kn-input", "knowbrew", "Draft fact.", time.Now().UTC(), false)
	runner := &subjectRunner{outputs: map[string]json.RawMessage{
		"knowbrew": json.RawMessage(fmt.Sprintf(
			`{"actions":[{"knowledge_id":%q,"resolution":{"kind":"new","knowledge_ids":[],"draft":null}}]}`,
			input.Knowledge.ID,
		)),
	}}
	service := Service{
		Settings: Settings{Concurrency: 2}, Repository: repository, Runner: runner,
		Claimer: runlock.FileClaimer{Root: root, Namespace: "subject-claims"},
	}
	summary, err := service.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.ChangedSubjects) != 1 || summary.ChangedSubjects[0] != "knowbrew" {
		t.Fatalf("summary = %#v", summary)
	}
	file, err := dataStore.FindKnowledge(input.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if file.Knowledge.OrganizedAt == nil {
		t.Fatalf("knowledge = %#v", file.Knowledge)
	}
	runner.mu.Lock()
	firstRunCalls := runner.calls
	runner.mu.Unlock()
	second, err := service.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runner.mu.Lock()
	secondRunCalls := runner.calls
	runner.mu.Unlock()
	if second.SubjectsSelected != 0 || secondRunCalls != firstRunCalls {
		t.Fatalf("second = %#v, calls = %d -> %d", second, firstRunCalls, secondRunCalls)
	}
}

func TestIssue22B009B015BrewPromptContainsOnlyCandidateHeadsWithoutOrigins(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC().Add(-time.Hour)
	for index := range 36 {
		seedKnowledge(
			t, dataStore, repository, fmt.Sprintf("kn-head-%02d", index), "knowbrew",
			fmt.Sprintf("Existing fact %02d.", index), base.Add(time.Duration(index)*time.Minute), true,
		)
	}
	input := seedKnowledge(t, dataStore, repository, "kn-input", "knowbrew", "Equivalent fact.", time.Now().UTC(), false)
	target := "kn-head-35"
	runner := &subjectRunner{outputs: map[string]json.RawMessage{
		"knowbrew": json.RawMessage(fmt.Sprintf(
			`{"actions":[{"knowledge_id":%q,"resolution":{"kind":"equivalent","knowledge_ids":[%q],"draft":null}}]}`,
			input.Knowledge.ID, target,
		)),
	}}
	finder := &fixedCandidateFinder{results: map[string][]string{"knowbrew": {target}}}
	service := Service{Repository: repository, Runner: runner, Candidates: finder}
	if _, err := service.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	prompt := runner.prompts["knowbrew"]
	if !strings.Contains(prompt, input.Knowledge.EstablishedBy) {
		t.Fatalf("prompt is missing input feedstock %s", input.Knowledge.EstablishedBy)
	}
	if strings.Contains(prompt, "fs-kn-head-") {
		t.Fatal("prompt exposes organized head feedstocks")
	}
	for _, required := range []string{"Never select the conclusion itself", "share a feedstock"} {
		if !strings.Contains(prompt, required) {
			t.Fatalf("prompt is missing constraint %q", required)
		}
	}
	if !strings.Contains(prompt, target) {
		t.Fatalf("prompt is missing candidate %s", target)
	}
	if strings.Contains(prompt, "kn-head-00") {
		t.Fatal("prompt contains a head that candidate search did not return")
	}
	finder.mu.Lock()
	allowed := append([]string(nil), finder.allowed["knowbrew"]...)
	finder.mu.Unlock()
	if len(allowed) != 36 || !slices.Contains(allowed, target) {
		t.Fatalf("allowed heads = %#v", allowed)
	}
	retained, err := dataStore.FindKnowledge(input.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retained.Knowledge.SupersededBy != target || retained.Knowledge.OrganizedAt == nil {
		t.Fatalf("equivalent input = %#v", retained.Knowledge)
	}
	file, err := dataStore.FindKnowledge(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Knowledge.Feedstocks) != 2 {
		t.Fatalf("target evidence = %#v", file.Knowledge.Feedstocks)
	}
}

func TestB021B022SubjectsRunConcurrentlyAndRemainIsolated(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "alpha", "beta")
	alpha := seedKnowledge(t, dataStore, repository, "kn-alpha", "alpha", "Alpha fact.", time.Now().UTC(), false)
	beta := seedKnowledge(t, dataStore, repository, "kn-beta", "beta", "Beta fact.", time.Now().UTC(), false)
	barrier := make(chan struct{})
	runner := &subjectRunner{
		barrier: barrier,
		outputs: map[string]json.RawMessage{
			"alpha": newActionOutput(alpha.Knowledge.ID),
			"beta":  newActionOutput(beta.Knowledge.ID),
		},
	}
	service := Service{
		Settings: Settings{Concurrency: 2}, Repository: repository, Runner: runner,
		Claimer: runlock.FileClaimer{Root: root, Namespace: "subject-claims"},
	}
	done := make(chan error, 1)
	go func() {
		_, err := service.Run(context.Background())
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	for runner.maximum.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("subjects did not run concurrently")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(barrier)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{alpha.Knowledge.ID, beta.Knowledge.ID} {
		file, err := dataStore.FindKnowledge(id)
		if err != nil {
			t.Fatal(err)
		}
		if file.Knowledge.OrganizedAt == nil {
			t.Fatalf("%s was not organized", id)
		}
	}
}

func TestIssue22B004OneSubjectUsesMultipleWorkersForIndependentGroups(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	head := seedKnowledge(
		t, dataStore, repository, "kn-head", "knowbrew", "Existing fact.", base, true,
	)
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First fact.", base.Add(time.Minute), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second fact.", base.Add(2*time.Minute), false,
	)
	barrier := make(chan struct{})
	runner := &groupConcurrencyRunner{
		ids: []string{first.Knowledge.ID, second.Knowledge.ID}, barrier: barrier,
	}
	service := Service{
		Settings: Settings{Concurrency: 2}, Repository: repository, Runner: runner,
		Claimer: runlock.FileClaimer{Root: root, Namespace: "subject-claims"},
		Candidates: &fixedCandidateFinder{results: map[string][]string{
			"knowbrew": {head.Knowledge.ID},
		}},
	}
	done := make(chan error, 1)
	go func() {
		_, err := service.Run(context.Background())
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	for runner.maximum.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("one Subject did not use multiple group workers")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(barrier)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, id := range runner.ids {
		file, err := dataStore.FindKnowledge(id)
		if err != nil || file.Knowledge.OrganizedAt == nil {
			t.Fatalf("%s = %#v, error = %v", id, file.Knowledge, err)
		}
	}
}

func TestBrewBatchSizeBoundsEveryPhase1Prompt(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	ids := []string{"kn-1", "kn-2", "kn-3", "kn-4", "kn-5"}
	for index, id := range ids {
		seedKnowledge(
			t, dataStore, repository, id, "knowbrew", "Fact "+id+".",
			base.Add(time.Duration(index)*time.Minute), false,
		)
	}
	runner := &batchRecordingRunner{ids: ids}
	summary, err := (Service{
		Settings: Settings{Concurrency: 3, BatchSize: 2}, Repository: repository, Runner: runner,
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || summary.SubjectsFailed != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	runner.mu.Lock()
	groupRuns, maxBatch := runner.groupRuns, runner.maxBatch
	runner.mu.Unlock()
	if groupRuns != 3 || maxBatch != 2 {
		t.Fatalf("Phase 1 calls = %d, largest batch = %d", groupRuns, maxBatch)
	}
	for _, id := range ids {
		file, err := dataStore.FindKnowledge(id)
		if err != nil || file.Knowledge.OrganizedAt == nil {
			t.Fatalf("%s = %#v, error = %v", id, file.Knowledge, err)
		}
	}
}

func TestPhase3SkipsLLMWithoutCandidatesAndOrganizesInputAsHead(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	input := seedKnowledge(
		t, dataStore, repository, "kn-input", "knowbrew", "Fact.", time.Now().UTC(), false,
	)
	runner := &batchRecordingRunner{ids: []string{input.Knowledge.ID}}
	summary, err := (Service{Repository: repository, Runner: runner}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || summary.SubjectsFailed != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	runner.mu.Lock()
	relateRuns := runner.relateRuns
	runner.mu.Unlock()
	if relateRuns != 0 {
		t.Fatalf("Phase 3 calls = %d", relateRuns)
	}
	file, err := dataStore.FindKnowledge(input.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	heads := domain.KnowledgeHeadsBySubject(map[string]domain.KnowledgeRecord{
		file.Knowledge.ID: {Knowledge: file.Knowledge},
	}, "knowbrew")
	if len(heads) != 1 || heads[0].Knowledge.ID != input.Knowledge.ID {
		t.Fatalf("Knowledge = %#v", file.Knowledge)
	}
}

func TestParallelAndSequentialBrewProduceSameRetainedKnowledgeGraph(t *testing.T) {
	sequential := runCrossCuttingBrewScenario(t, 1)
	parallel := runCrossCuttingBrewScenario(t, 4)
	if sequential.maximum != 1 {
		t.Fatalf("sequential maximum LLM calls = %d", sequential.maximum)
	}
	if parallel.maximum < 2 {
		t.Fatalf("parallel maximum LLM calls = %d", parallel.maximum)
	}
	for _, result := range []brewScenarioResult{sequential, parallel} {
		if result.laterCalls != 2 {
			t.Fatalf("later Phase 3 calls = %d", result.laterCalls)
		}
		for _, inputID := range []string{"kn-phase-same", "kn-phase-partial", "kn-phase-opposed"} {
			if !slices.Contains(result.completions, fmt.Sprintf("%s:%s", agent.TaskBrewCompare, inputID)) {
				t.Fatalf("Phase 2 completion for %s is missing: %#v", inputID, result.completions)
			}
		}
	}
	firstCompletion := slices.Index(
		parallel.completions, fmt.Sprintf("%s:%s", agent.TaskBrewRelate, "kn-stable-first"),
	)
	laterCompletion := slices.Index(
		parallel.completions, fmt.Sprintf("%s:%s", agent.TaskBrewRelate, "kn-later"),
	)
	if laterCompletion < 0 || firstCompletion < 0 || laterCompletion >= firstCompletion {
		t.Fatalf("parallel completion order was not perturbed: %#v", parallel.completions)
	}
	if sequential.graph != parallel.graph {
		t.Fatalf(
			"parallel Brew differs from sequential Brew:\nsequential: %s\nparallel:   %s",
			sequential.graph, parallel.graph,
		)
	}
}

func TestIssue22B008DiscardRetainsInvalidatedInputAtomically(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	head := seedKnowledge(t, dataStore, repository, "kn-head", "knowbrew", "Existing fact.", base, true)
	input := seedKnowledge(
		t, dataStore, repository, "kn-discard", "knowbrew", "Temporary noise.", base.Add(time.Minute), false,
	)
	runner := &subjectRunner{outputs: map[string]json.RawMessage{
		"knowbrew": json.RawMessage(fmt.Sprintf(
			`{"actions":[{"knowledge_id":%q,"resolution":{"kind":"discard","knowledge_ids":[],"draft":null}}]}`,
			input.Knowledge.ID,
		)),
	}}
	service := Service{
		Repository: repository, Runner: runner,
		Candidates: &fixedCandidateFinder{results: map[string][]string{
			"knowbrew": {head.Knowledge.ID},
		}},
	}

	summary, err := service.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || len(summary.ChangedSubjects) != 1 ||
		summary.ChangedSubjects[0] != "knowbrew" {
		t.Fatalf("summary = %#v", summary)
	}
	retained, err := dataStore.FindKnowledge(input.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retained.Knowledge.OrganizedAt == nil || retained.Knowledge.InvalidatedAt == nil ||
		domain.EffectiveKnowledgeStatus(retained.Knowledge) != domain.StatusInvalidated {
		t.Fatalf("discarded input = %#v", retained.Knowledge)
	}
}

func TestIssue22B007InvalidOrganizationPlanCanRetryOnlyUnfinishedInputs(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew", "other")
	base := time.Now().UTC()
	head := seedKnowledge(t, dataStore, repository, "kn-head", "knowbrew", "Existing fact.", base, true)
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First fact.", base.Add(time.Minute), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second fact.", base.Add(2*time.Minute), false,
	)
	finder := &fixedCandidateFinder{results: map[string][]string{"knowbrew": {head.Knowledge.ID}}}
	firstRun := crossCuttingRunner{
		ids: []string{first.Knowledge.ID, second.Knowledge.ID},
		judgments: map[string]json.RawMessage{
			first.Knowledge.ID: json.RawMessage(
				`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
			),
			second.Knowledge.ID: json.RawMessage(fmt.Sprintf(
				`{"judgment":{"kind":"partial","target_id":%q,"draft":{"type":"property","subject":"other","statement":"Invalid merged fact.","rationale":""}}}`,
				head.Knowledge.ID,
			)),
		},
	}
	summary, err := (Service{
		Repository: repository, Runner: firstRun, Candidates: finder,
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsFailed != 1 ||
		!slices.Equal(summary.ChangedSubjects, []string{"knowbrew"}) {
		t.Fatalf("first summary = %#v", summary)
	}
	firstFile, err := dataStore.FindKnowledge(first.Knowledge.ID)
	if err != nil || firstFile.Knowledge.OrganizedAt == nil {
		t.Fatalf("applied input = %#v, error = %v", firstFile.Knowledge, err)
	}
	firstUpdated := firstFile.Knowledge.Updated
	secondFile, err := dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil || secondFile.Knowledge.OrganizedAt != nil {
		t.Fatalf("unfinished input = %#v, error = %v", secondFile.Knowledge, err)
	}

	secondRun := crossCuttingRunner{
		ids: []string{second.Knowledge.ID},
		judgments: map[string]json.RawMessage{
			second.Knowledge.ID: json.RawMessage(
				`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
			),
		},
	}
	summary, err = (Service{
		Repository: repository, Runner: secondRun, Candidates: finder,
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || summary.SubjectsFailed != 0 {
		t.Fatalf("second summary = %#v", summary)
	}
	firstFile, err = dataStore.FindKnowledge(first.Knowledge.ID)
	if err != nil || !firstFile.Knowledge.Updated.Equal(firstUpdated) {
		t.Fatalf("applied input changed on retry = %#v, error = %v", firstFile.Knowledge, err)
	}
	secondFile, err = dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil || secondFile.Knowledge.OrganizedAt == nil {
		t.Fatalf("retried input = %#v, error = %v", secondFile.Knowledge, err)
	}
}

func TestB023BrewProcessesOnlyNewInputs(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	first := seedKnowledge(t, dataStore, repository, "kn-first", "knowbrew", "First fact.", time.Now().UTC(), false)
	runner := &subjectRunner{outputs: map[string]json.RawMessage{"knowbrew": newActionOutput(first.Knowledge.ID)}}
	service := Service{Repository: repository, Runner: runner}
	if _, err := service.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	firstFile, err := dataStore.FindKnowledge(first.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	firstUpdated := firstFile.Knowledge.Updated
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second fact.",
		time.Now().UTC().Add(time.Minute), false,
	)
	runner.outputs["knowbrew"] = newActionOutput(second.Knowledge.ID)
	if _, err := service.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	firstFile, err = dataStore.FindKnowledge(first.Knowledge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !firstFile.Knowledge.Updated.Equal(firstUpdated) {
		t.Fatalf("already organized Knowledge changed: %s -> %s", firstUpdated, firstFile.Knowledge.Updated)
	}
	secondFile, err := dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil || secondFile.Knowledge.OrganizedAt == nil {
		t.Fatalf("second Knowledge = %#v, error = %v", secondFile.Knowledge, err)
	}
}

func TestIssue22B007OrganizationLeavesInputsAddedAfterSnapshotForNextRun(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First fact.",
		time.Now().UTC(), false,
	)
	barrier := make(chan struct{})
	runner := &subjectRunner{
		barrier: barrier,
		outputs: map[string]json.RawMessage{"knowbrew": newActionOutput(first.Knowledge.ID)},
	}
	service := Service{Repository: repository, Runner: runner}
	done := make(chan struct {
		summary Summary
		err     error
	}, 1)
	go func() {
		summary, err := service.Run(context.Background())
		done <- struct {
			summary Summary
			err     error
		}{summary: summary, err: err}
	}()
	deadline := time.After(5 * time.Second)
	for runner.active.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("Brew did not reach Phase 1 after loading its snapshot")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second fact.",
		time.Now().UTC().Add(time.Minute), false,
	)
	close(barrier)
	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.summary.SubjectsProcessed != 1 || result.summary.SubjectsFailed != 0 {
		t.Fatalf("first summary = %#v", result.summary)
	}
	firstFile, err := dataStore.FindKnowledge(first.Knowledge.ID)
	if err != nil || firstFile.Knowledge.OrganizedAt == nil {
		t.Fatalf("first Knowledge = %#v, error = %v", firstFile.Knowledge, err)
	}
	secondFile, err := dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil || secondFile.Knowledge.OrganizedAt != nil {
		t.Fatalf("new input = %#v, error = %v", secondFile.Knowledge, err)
	}
	firstUpdated := firstFile.Knowledge.Updated
	runner.outputs["knowbrew"] = newActionOutput(second.Knowledge.ID)
	summary, err := service.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || summary.SubjectsFailed != 0 {
		t.Fatalf("second summary = %#v", summary)
	}
	firstFile, err = dataStore.FindKnowledge(first.Knowledge.ID)
	if err != nil || !firstFile.Knowledge.Updated.Equal(firstUpdated) {
		t.Fatalf("snapshot input changed on retry = %#v, error = %v", firstFile.Knowledge, err)
	}
	secondFile, err = dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil || secondFile.Knowledge.OrganizedAt == nil {
		t.Fatalf("new input after retry = %#v, error = %v", secondFile.Knowledge, err)
	}
}

func TestCommitGroupPlanMapsGeneratedKnowledgeIDByInput(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	firstHead := seedKnowledge(
		t, dataStore, repository, "kn-first-head", "knowbrew", "First existing fact.",
		base, true,
	)
	secondHead := seedKnowledge(
		t, dataStore, repository, "kn-second-head", "knowbrew", "Second existing fact.",
		base.Add(time.Minute), true,
	)
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First addition.",
		base.Add(2*time.Minute), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second addition.",
		base.Add(3*time.Minute), false,
	)
	snapshot, _, err := loadSubjectSnapshot(repository, newFeedstockCache(), "knowbrew")
	if err != nil {
		t.Fatal(err)
	}
	resources, _, err := loadPromptResources(repository, "knowbrew")
	if err != nil {
		t.Fatal(err)
	}
	plan := groupPlan{
		Group: semanticGroup{
			Subject: "knowbrew", StableKey: first.Knowledge.ID,
			Inputs: []domain.KnowledgeRecord{second, first}, Digests: snapshot.Digests,
		},
		Actions: map[string]domain.OrganizationAction{
			first.Knowledge.ID: {
				KnowledgeID: first.Knowledge.ID,
				Resolution: domain.Resolution{
					Kind: domain.ResolutionComplements, KnowledgeIDs: []string{firstHead.Knowledge.ID},
					Draft: &domain.KnowledgeDraft{
						Type: "property", Subject: "knowbrew", Statement: "First merged fact.",
					},
				},
			},
			second.Knowledge.ID: {
				KnowledgeID: second.Knowledge.ID,
				Resolution: domain.Resolution{
					Kind: domain.ResolutionComplements, KnowledgeIDs: []string{secondHead.Knowledge.ID},
					Draft: &domain.KnowledgeDraft{
						Type: "property", Subject: "knowbrew", Statement: "Second merged fact.",
					},
				},
			},
		},
		GeneratedIDByInput: map[string]string{
			first.Knowledge.ID:  "kn-first-merged",
			second.Knowledge.ID: "kn-second-merged",
		},
	}
	if _, err := commitGroupPlan(
		context.Background(), repository, resources, plan, snapshot.Records,
	); err != nil {
		t.Fatal(err)
	}
	firstMerged, err := dataStore.FindKnowledge("kn-first-merged")
	if err != nil || !slices.Equal(
		firstMerged.Knowledge.Supersedes,
		domain.UniqueSorted([]string{first.Knowledge.ID, firstHead.Knowledge.ID}),
	) {
		t.Fatalf("first merged Knowledge = %#v, error = %v", firstMerged, err)
	}
	secondMerged, err := dataStore.FindKnowledge("kn-second-merged")
	if err != nil || !slices.Equal(
		secondMerged.Knowledge.Supersedes,
		domain.UniqueSorted([]string{second.Knowledge.ID, secondHead.Knowledge.ID}),
	) {
		t.Fatalf("second merged Knowledge = %#v, error = %v", secondMerged, err)
	}
}

func TestCommitGroupsDoNotRepeatFullKnowledgeScan(t *testing.T) {
	root := t.TempDir()
	dataStore, baseRepository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	ids := []string{"kn-first", "kn-second", "kn-third", "kn-fourth"}
	for index, id := range ids {
		seedKnowledge(
			t, dataStore, baseRepository, id, "knowbrew", "Fact "+id+".",
			base.Add(time.Duration(index)*time.Minute), false,
		)
	}
	repository := &listCountingRepository{Repository: baseRepository}
	runner := &batchRecordingRunner{ids: ids}
	service := Service{Repository: repository, Runner: runner}
	pool := llmWorkerPool{runner: runner, slots: make(chan struct{}, 4)}
	result := service.processSubject(
		context.Background(),
		newFeedstockCache(),
		pool,
		&brewProgress{display: silentProgress{}, workers: pool.limit()},
		"knowbrew",
		len(ids),
	)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !result.changed {
		t.Fatal("no semantic group was committed")
	}
	if calls := repository.listCalls.Load(); calls != 1 {
		t.Fatalf("ListKnowledge calls = %d", calls)
	}
	for _, id := range ids {
		file, err := dataStore.FindKnowledge(id)
		if err != nil || file.Knowledge.OrganizedAt == nil {
			t.Fatalf("%s = %#v, error = %v", id, file.Knowledge, err)
		}
	}
}

func TestBrewCommitsStableReadyGroupBeforeLaterGroupFinishes(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	head := seedKnowledge(
		t, dataStore, repository, "kn-head", "knowbrew", "Existing fact.", base, true,
	)
	first := seedKnowledge(
		t, dataStore, repository, "kn-first", "knowbrew", "First fact.",
		base.Add(time.Minute), false,
	)
	second := seedKnowledge(
		t, dataStore, repository, "kn-second", "knowbrew", "Second fact.",
		base.Add(2*time.Minute), false,
	)
	runner := &incrementalCommitRunner{
		first: first.Knowledge.ID, second: second.Knowledge.ID,
		secondStarted: make(chan struct{}), releaseSecond: make(chan struct{}),
	}
	service := Service{
		Settings: Settings{Concurrency: 2}, Repository: repository, Runner: runner,
		Candidates: &fixedCandidateFinder{results: map[string][]string{
			"knowbrew": {head.Knowledge.ID},
		}},
	}
	done := make(chan struct {
		summary Summary
		err     error
	}, 1)
	go func() {
		summary, err := service.Run(context.Background())
		done <- struct {
			summary Summary
			err     error
		}{summary: summary, err: err}
	}()
	select {
	case <-runner.secondStarted:
	case <-time.After(5 * time.Second):
		close(runner.releaseSecond)
		result := <-done
		t.Fatalf("later group did not start: summary = %#v, error = %v", result.summary, result.err)
	}
	deadline := time.After(5 * time.Second)
	for {
		file, err := dataStore.FindKnowledge(first.Knowledge.ID)
		if err != nil {
			close(runner.releaseSecond)
			<-done
			t.Fatal(err)
		}
		if file.Knowledge.OrganizedAt != nil {
			break
		}
		select {
		case <-deadline:
			close(runner.releaseSecond)
			result := <-done
			t.Fatalf("ready group was not committed: summary = %#v, error = %v", result.summary, result.err)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(runner.releaseSecond)
	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.summary.SubjectsProcessed != 1 || result.summary.SubjectsFailed != 0 {
		t.Fatalf("summary = %#v", result.summary)
	}
	secondFile, err := dataStore.FindKnowledge(second.Knowledge.ID)
	if err != nil || secondFile.Knowledge.OrganizedAt == nil {
		t.Fatalf("later group = %#v, error = %v", secondFile.Knowledge, err)
	}
}

func newBrewStore(t *testing.T, root string, subjects ...string) (*store.Store, Repository) {
	t.Helper()
	dataStore, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, subject := range subjects {
		if _, err := dataStore.EnsureMaster("subjects", domain.MasterEntry{Name: subject}); err != nil {
			t.Fatal(err)
		}
	}
	return dataStore, repositoryForTest(dataStore)
}

func seedKnowledge(
	t *testing.T,
	dataStore *store.Store,
	repository Repository,
	id,
	subject,
	statement string,
	timestamp time.Time,
	organized bool,
) domain.KnowledgeRecord {
	t.Helper()
	draftedAt := timestamp
	extractedAt := timestamp
	feedstock := domain.Feedstock{
		Schema: domain.SchemaVersion, ID: "fs-" + id, TurnID: "turn-" + id,
		Session: domain.SessionRef{ID: "session-" + id}, Timestamp: timestamp,
		Agent: "codex", Types: []domain.KnowledgeType{"property"}, Summary: statement,
		DraftedAt: &draftedAt, ExtractedAt: &extractedAt,
	}
	if err := dataStore.WriteFeedstock(feedstock); err != nil {
		t.Fatal(err)
	}
	knowledge := domain.Knowledge{
		ID: id, Created: timestamp, Updated: timestamp, EstablishedBy: feedstock.ID,
		Type: "property", Subject: subject, Feedstocks: []string{feedstock.ID},
		Status: domain.StatusPending,
	}
	if organized {
		organizedAt := timestamp
		knowledge.OrganizedAt = &organizedAt
	}
	record := domain.KnowledgeRecord{
		Knowledge: knowledge, Statement: statement, Established: feedstock,
	}
	if err := repository.Transaction(context.Background(), func(transaction storage.Transaction) error {
		return transaction.StageKnowledge(record)
	}); err != nil {
		t.Fatal(err)
	}
	return record
}

func newActionOutput(id string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"actions":[{"knowledge_id":%q,"resolution":{"kind":"new","knowledge_ids":[],"draft":null}}]}`,
		id,
	))
}

func runCrossCuttingBrewScenario(t *testing.T, concurrency int) brewScenarioResult {
	t.Helper()
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	target := seedKnowledge(
		t, dataStore, repository, "kn-existing-head", "knowbrew", "Existing fact.", base, true,
	)
	inputIDs := []string{
		"kn-stable-first",
		"kn-phase-first", "kn-phase-same", "kn-phase-partial", "kn-phase-opposed",
		"kn-later",
	}
	for index, id := range inputIDs {
		seedKnowledge(
			t, dataStore, repository, id, "knowbrew", "Input "+id+".",
			base.Add(time.Duration(index+1)*time.Minute), false,
		)
	}
	runner := &phaseOrderingRunner{
		first: "kn-stable-first", phaseSame: "kn-phase-same",
		phasePartial: "kn-phase-partial", phaseOpposed: "kn-phase-opposed",
		later: "kn-later", target: target.Knowledge.ID,
	}
	summary, err := (Service{
		Settings: Settings{Concurrency: concurrency}, Repository: repository,
		Runner: runner, Candidates: preferredCurrentCandidateFinder{preferred: target.Knowledge.ID},
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || summary.SubjectsFailed != 0 ||
		!slices.Equal(summary.ChangedSubjects, []string{"knowbrew"}) {
		t.Fatalf("summary = %#v", summary)
	}
	for _, id := range inputIDs {
		if _, err := dataStore.FindKnowledge(id); err != nil {
			t.Fatalf("input %s was not retained: %v", id, err)
		}
	}
	runner.mu.Lock()
	laterCalls := runner.laterCalls
	completions := append([]string(nil), runner.completions...)
	runner.mu.Unlock()
	return brewScenarioResult{
		graph: logicalKnowledgeGraph(t, repository), maximum: runner.maximum.Load(),
		laterCalls: laterCalls, completions: completions,
	}
}

func logicalKnowledgeGraph(t *testing.T, repository Repository) string {
	t.Helper()
	documents, warnings, err := repository.ListKnowledge()
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("knowledge warnings = %#v", warnings)
	}
	labels := make(map[string]string, len(documents))
	for _, document := range documents {
		labels[document.Knowledge.ID] = document.Statement
	}
	type logicalKnowledge struct {
		Statement     string        `json:"statement"`
		Rationale     string        `json:"rationale,omitempty"`
		EstablishedBy string        `json:"established_by"`
		Feedstocks    []string      `json:"feedstocks"`
		Supersedes    []string      `json:"supersedes,omitempty"`
		SupersededBy  string        `json:"superseded_by,omitempty"`
		Status        domain.Status `json:"status"`
		Organized     bool          `json:"organized"`
		Invalidated   bool          `json:"invalidated"`
	}
	result := make([]logicalKnowledge, 0, len(documents))
	for _, document := range documents {
		supersedes := make([]string, 0, len(document.Knowledge.Supersedes))
		for _, id := range document.Knowledge.Supersedes {
			supersedes = append(supersedes, labels[id])
		}
		slices.Sort(supersedes)
		result = append(result, logicalKnowledge{
			Statement: document.Statement, Rationale: document.Rationale,
			EstablishedBy: document.Knowledge.EstablishedBy,
			Feedstocks:    append([]string(nil), document.Knowledge.Feedstocks...),
			Supersedes:    supersedes,
			SupersededBy:  labels[document.Knowledge.SupersededBy],
			Status:        domain.EffectiveKnowledgeStatus(document.Knowledge),
			Organized:     document.Knowledge.OrganizedAt != nil,
			Invalidated:   document.Knowledge.InvalidatedAt != nil,
		})
	}
	slices.SortFunc(result, func(left, right logicalKnowledge) int {
		return strings.Compare(left.Statement, right.Statement)
	})
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type recordingProgress struct {
	mu    sync.Mutex
	lines []string
}

func (display *recordingProgress) Write(data []byte) (int, error) { return len(data), nil }
func (display *recordingProgress) Start(line string)              { display.record(line) }
func (display *recordingProgress) Update(line string)             { display.record(line) }
func (display *recordingProgress) Complete(line string)           { display.record(line) }
func (display *recordingProgress) Errorf(string, ...any)          {}
func (display *recordingProgress) Verbosef(string, ...any)        {}

func (display *recordingProgress) record(line string) {
	display.mu.Lock()
	defer display.mu.Unlock()
	display.lines = append(display.lines, line)
}

func (display *recordingProgress) snapshot() []string {
	display.mu.Lock()
	defer display.mu.Unlock()
	return append([]string(nil), display.lines...)
}

func TestBrewProgressCountsBatchesAndGroupsNotSubjects(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	ids := []string{"kn-1", "kn-2", "kn-3", "kn-4", "kn-5"}
	for index, id := range ids {
		seedKnowledge(
			t, dataStore, repository, id, "knowbrew", "Fact "+id+".",
			base.Add(time.Duration(index)*time.Minute), false,
		)
	}
	display := &recordingProgress{}
	runner := &batchRecordingRunner{ids: ids}
	summary, err := (Service{
		Settings:   Settings{Concurrency: 3, BatchSize: 2},
		Repository: repository, Runner: runner, Progress: display,
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.SubjectsProcessed != 1 || summary.SubjectsFailed != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	lines := display.snapshot()
	if len(lines) == 0 {
		t.Fatal("no progress was reported")
	}
	if lines[0] != "Brewing · reading knowledge · 3 workers · "+agent.FormatUsage(agent.Usage{}) {
		t.Fatalf("first line = %q", lines[0])
	}
	var final string
	for _, line := range lines {
		if strings.HasPrefix(line, "Brewing · ") && strings.Contains(line, "batches") {
			final = line
		}
	}
	for _, want := range []string{"3/3 batches", "5/5 groups", "5 committed", "3 workers"} {
		if !strings.Contains(final, want) {
			t.Fatalf("progress %q does not report %q", final, want)
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "Brewing · ") && strings.Contains(line, "subjects") {
			t.Fatalf("progress line counts subjects: %q", line)
		}
	}
}

type blockingBatchRunner struct {
	blockedIDs    []string
	blockedOnce   sync.Once
	blockedActive chan struct{}
	release       chan struct{}
}

func (runner *blockingBatchRunner) Run(
	_ context.Context,
	task agent.Task,
	_ string,
	prompt string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		blocked := false
		groups := make([]map[string][]string, 0)
		for _, id := range runner.blockedIDs {
			if strings.Contains(prompt, `"id": "`+id+`"`) {
				blocked = true
			}
		}
		if blocked {
			runner.blockedOnce.Do(func() { close(runner.blockedActive) })
			<-runner.release
		}
		for _, id := range knowledgeIDsInPrompt(prompt) {
			groups = append(groups, map[string][]string{"knowledge_ids": {id}})
		}
		output, err := json.Marshal(map[string]any{"groups": groups})
		return agent.RunResult{Output: output}, err
	case agent.TaskBrewRelate:
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func knowledgeIDsInPrompt(prompt string) []string {
	var ids []string
	for _, line := range strings.Split(prompt, "\n") {
		trimmed := strings.TrimSpace(line)
		prefix := `"id": "`
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		rest := trimmed[len(prefix):]
		end := strings.Index(rest, `"`)
		if end < 0 {
			continue
		}
		ids = append(ids, rest[:end])
	}
	return ids
}

func TestBrewCommitsEarlyBatchWhileLaterBatchIsStillPartitioning(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	ids := []string{"kn-1", "kn-2", "kn-3", "kn-4"}
	for index, id := range ids {
		seedKnowledge(
			t, dataStore, repository, id, "knowbrew", "Fact "+id+".",
			base.Add(time.Duration(index)*time.Minute), false,
		)
	}
	runner := &blockingBatchRunner{
		blockedIDs:    []string{"kn-3", "kn-4"},
		blockedActive: make(chan struct{}),
		release:       make(chan struct{}),
	}
	service := Service{
		Settings:   Settings{Concurrency: 4, BatchSize: 2},
		Repository: repository, Runner: runner,
	}
	done := make(chan error, 1)
	go func() {
		_, err := service.Run(context.Background())
		done <- err
	}()
	select {
	case <-runner.blockedActive:
	case <-time.After(5 * time.Second):
		close(runner.release)
		<-done
		t.Fatal("the later batch never started partitioning")
	}
	deadline := time.After(5 * time.Second)
	for {
		organized := 0
		for _, id := range []string{"kn-1", "kn-2"} {
			file, err := dataStore.FindKnowledge(id)
			if err != nil {
				close(runner.release)
				<-done
				t.Fatal(err)
			}
			if file.Knowledge.OrganizedAt != nil {
				organized++
			}
		}
		if organized == 2 {
			break
		}
		select {
		case <-deadline:
			close(runner.release)
			<-done
			t.Fatal("the first batch was not committed while a later batch was partitioning")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(runner.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		file, err := dataStore.FindKnowledge(id)
		if err != nil || file.Knowledge.OrganizedAt == nil {
			t.Fatalf("%s = %#v, error = %v", id, file.Knowledge, err)
		}
	}
}

type phase3BlockingRunner struct {
	relateActive chan struct{}
	relateOnce   sync.Once
	release      chan struct{}
}

func (runner *phase3BlockingRunner) Run(
	_ context.Context,
	task agent.Task,
	_ string,
	prompt string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		groups := make([]map[string][]string, 0)
		for _, id := range knowledgeIDsInPrompt(prompt) {
			groups = append(groups, map[string][]string{"knowledge_ids": {id}})
		}
		output, err := json.Marshal(map[string]any{"groups": groups})
		return agent.RunResult{Output: output}, err
	case agent.TaskBrewRelate:
		runner.relateOnce.Do(func() { close(runner.relateActive) })
		<-runner.release
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func TestBrewCountsABatchOnlyAfterItsGroupsAreCommitted(t *testing.T) {
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	head := seedKnowledge(
		t, dataStore, repository, "kn-head", "knowbrew", "Existing fact.", base, true,
	)
	for index, id := range []string{"kn-1", "kn-2"} {
		seedKnowledge(
			t, dataStore, repository, id, "knowbrew", "Fact "+id+".",
			base.Add(time.Duration(index+1)*time.Minute), false,
		)
	}
	display := &recordingProgress{}
	runner := &phase3BlockingRunner{
		relateActive: make(chan struct{}), release: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		_, err := (Service{
			Settings:   Settings{Concurrency: 2, BatchSize: 2},
			Repository: repository, Runner: runner, Progress: display,
			Candidates: &fixedCandidateFinder{results: map[string][]string{
				"knowbrew": {head.Knowledge.ID},
			}},
		}).Run(context.Background())
		done <- err
	}()
	select {
	case <-runner.relateActive:
	case <-time.After(5 * time.Second):
		close(runner.release)
		<-done
		t.Fatal("phase 3 never started")
	}
	// Phase 1 for the only batch has finished, but nothing is committed yet.
	for _, line := range display.snapshot() {
		if strings.Contains(line, "1/1 batches") {
			t.Fatalf("a batch was counted before its groups were committed: %q", line)
		}
	}
	close(runner.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var final string
	for _, line := range display.snapshot() {
		if strings.HasPrefix(line, "Brewing · ") && strings.Contains(line, "batches") {
			final = line
		}
	}
	for _, want := range []string{"1/1 batches", "2/2 groups", "2 committed"} {
		if !strings.Contains(final, want) {
			t.Fatalf("progress %q does not report %q", final, want)
		}
	}
}

type lookaheadRunner struct {
	mu           sync.Mutex
	phase1Calls  int
	relateActive chan struct{}
	relateOnce   sync.Once
	release      chan struct{}
}

func (runner *lookaheadRunner) Run(
	_ context.Context,
	task agent.Task,
	_ string,
	prompt string,
) (agent.RunResult, error) {
	switch task {
	case agent.TaskBrewGroup:
		runner.mu.Lock()
		runner.phase1Calls++
		runner.mu.Unlock()
		groups := make([]map[string][]string, 0)
		for _, id := range knowledgeIDsInPrompt(prompt) {
			groups = append(groups, map[string][]string{"knowledge_ids": {id}})
		}
		output, err := json.Marshal(map[string]any{"groups": groups})
		return agent.RunResult{Output: output}, err
	case agent.TaskBrewRelate:
		runner.relateOnce.Do(func() { close(runner.relateActive) })
		<-runner.release
		return agent.RunResult{Output: json.RawMessage(
			`{"judgment":{"kind":"different","target_id":null,"draft":null}}`,
		)}, nil
	default:
		return agent.RunResult{}, fmt.Errorf("unexpected task %s", task)
	}
}

func TestBrewStopsPhaseOneFromRunningAheadOfCommits(t *testing.T) {
	const concurrency = 2
	root := t.TempDir()
	dataStore, repository := newBrewStore(t, root, "knowbrew")
	base := time.Now().UTC()
	head := seedKnowledge(
		t, dataStore, repository, "kn-head", "knowbrew", "Existing fact.", base, true,
	)
	for index := range 10 {
		seedKnowledge(
			t, dataStore, repository, fmt.Sprintf("kn-%d", index+1), "knowbrew",
			fmt.Sprintf("Fact %d.", index+1),
			base.Add(time.Duration(index+1)*time.Minute), false,
		)
	}
	runner := &lookaheadRunner{
		relateActive: make(chan struct{}), release: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		_, err := (Service{
			Settings:   Settings{Concurrency: concurrency, BatchSize: 1},
			Repository: repository, Runner: runner,
			Candidates: &fixedCandidateFinder{results: map[string][]string{
				"knowbrew": {head.Knowledge.ID},
			}},
		}).Run(context.Background())
		done <- err
	}()
	select {
	case <-runner.relateActive:
	case <-time.After(5 * time.Second):
		close(runner.release)
		<-done
		t.Fatal("phase 3 never started")
	}
	// Nothing can commit while Phase 3 is blocked, so Phase 1 must stall at the
	// admission limit instead of partitioning all ten batches.
	time.Sleep(200 * time.Millisecond)
	runner.mu.Lock()
	calls := runner.phase1Calls
	runner.mu.Unlock()
	if calls > concurrency {
		close(runner.release)
		<-done
		t.Fatalf("phase 1 ran ahead of commits: %d calls for %d slots", calls, concurrency)
	}
	close(runner.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	runner.mu.Lock()
	calls = runner.phase1Calls
	runner.mu.Unlock()
	if calls != 10 {
		t.Fatalf("phase 1 calls = %d, want one per batch", calls)
	}
}
