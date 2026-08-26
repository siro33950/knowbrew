package brew

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/siro33950/knowbrew/internal/application/agent"
	"github.com/siro33950/knowbrew/internal/application/diagnostic"
	knowledgeapp "github.com/siro33950/knowbrew/internal/application/knowledge"
	"github.com/siro33950/knowbrew/internal/domain"
)

const defaultConcurrency = 5
const defaultBatchSize = 50

type Summary struct {
	SubjectsSelected  int                  `json:"subjects_selected"`
	SubjectsPending   int                  `json:"subjects_pending"`
	SubjectsProcessed int                  `json:"subjects_processed"`
	SubjectsFailed    int                  `json:"subjects_failed"`
	ChangedSubjects   []string             `json:"changed_subjects"`
	Usage             agent.UsageReport    `json:"usage"`
	Failures          []SubjectFailure     `json:"failures,omitempty"`
	Warnings          []diagnostic.Warning `json:"warnings,omitempty"`
}

type SubjectFailure struct {
	Subject string `json:"subject"`
	Reason  string `json:"reason"`
}

type subjectRunResult struct {
	subject  string
	changed  bool
	usage    agent.Usage
	warnings []diagnostic.Warning
	err      error
}

type phaseRunResult[T any] struct {
	value T
	usage agent.Usage
	err   error
}

// brewProgress reports the units Brew actually executes: Phase 1 batches and
// semantic groups. Subjects only bound selection and claims, so a Subject-level
// line stays still for hours on a large Subject.
type brewProgress struct {
	display Progress
	workers int

	mu              sync.Mutex
	usage           agent.Usage
	batchesDone     int
	batchesTotal    int
	groupsDone      int
	groupsTotal     int
	groupsCommitted int
}

func (progress *brewProgress) expectBatches(count int) {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.batchesTotal += count
	progress.renderLocked()
}

// finishBatch counts a batch only once every group it produced has been
// committed or failed. Phase 1 alone organizes nothing.
func (progress *brewProgress) finishBatch() {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.batchesDone++
	progress.renderLocked()
}

func (progress *brewProgress) expectGroups(count int) {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.groupsTotal += count
	progress.renderLocked()
}

func (progress *brewProgress) finishGroup(usage agent.Usage) {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.groupsDone++
	progress.usage.Add(usage)
	progress.renderLocked()
}

func (progress *brewProgress) commitGroup(usage agent.Usage) {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.groupsCommitted++
	progress.usage.Add(usage)
	progress.renderLocked()
}

func (progress *brewProgress) addUsage(usage agent.Usage) {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.usage.Add(usage)
	progress.renderLocked()
}

func (progress *brewProgress) start() {
	progress.mu.Lock()
	defer progress.mu.Unlock()
	progress.display.Start(progress.lineLocked())
}

func (progress *brewProgress) renderLocked() {
	progress.display.Update(progress.lineLocked())
}

func (progress *brewProgress) lineLocked() string {
	if progress.batchesTotal == 0 {
		return fmt.Sprintf(
			"Brewing · reading knowledge · %d workers · %s",
			progress.workers, agent.FormatUsage(progress.usage),
		)
	}
	return fmt.Sprintf(
		"Brewing · %d/%d batches · %d/%d groups · %d committed · %d workers · %s",
		progress.batchesDone, progress.batchesTotal,
		progress.groupsDone, progress.groupsTotal, progress.groupsCommitted,
		progress.workers, agent.FormatUsage(progress.usage),
	)
}

type llmWorkerPool struct {
	runner agent.Runner
	slots  chan struct{}
}

func (pool llmWorkerPool) Run(
	ctx context.Context,
	task agent.Task,
	key,
	prompt string,
) (agent.RunResult, error) {
	select {
	case pool.slots <- struct{}{}:
		defer func() { <-pool.slots }()
	case <-ctx.Done():
		return agent.RunResult{}, ctx.Err()
	}
	return pool.runner.Run(ctx, task, key, prompt)
}

func (pool llmWorkerPool) limit() int {
	return cap(pool.slots)
}

func (service Service) Run(ctx context.Context) (Summary, error) {
	return service.RunWithOptions(ctx, Options{})
}

func (service Service) RunWithOptions(ctx context.Context, options Options) (Summary, error) {
	if options.Max < 0 {
		return Summary{}, errors.New("maximum subjects must be greater than zero")
	}
	if service.Repository == nil {
		return Summary{}, errors.New("brew repository is required")
	}
	if err := service.Repository.EnsureLayout(); err != nil {
		return Summary{}, err
	}
	ctx, err := withKnowledgeTypes(ctx, service.Repository)
	if err != nil {
		return Summary{}, err
	}
	display := service.progress()
	summary := Summary{
		ChangedSubjects: []string{},
		Usage: agent.NewUsageReport(
			service.Settings.Backend, service.Settings.Model, agent.Usage{},
		),
	}
	if service.Lifecycle != nil {
		_, warnings, reconcileErr := knowledgeapp.Reconcile(ctx, service.Lifecycle)
		diagnostic.Add(&summary.Warnings, display, warnings...)
		if reconcileErr != nil {
			return summary, reconcileErr
		}
	}
	if service.SearchIndex != nil {
		warnings, syncErr := service.SearchIndex.Sync(ctx)
		diagnostic.Add(&summary.Warnings, display, warnings...)
		if syncErr != nil {
			return summary, fmt.Errorf("synchronize search index before brew: %w", syncErr)
		}
	}
	documents, warnings, err := service.Repository.ListKnowledge()
	diagnostic.Add(&summary.Warnings, display, warnings...)
	if err != nil {
		return summary, err
	}
	subjectMasters, masterWarnings, err := service.Repository.LoadMasters("subjects")
	diagnostic.Add(&summary.Warnings, display, masterWarnings...)
	if err != nil {
		return summary, err
	}
	allSubjects, undefined := partitionDefinedSubjects(documents, subjectMasters)
	diagnostic.Add(&summary.Warnings, display, undefined...)
	selected := allSubjects
	if options.Max > 0 && len(selected) > options.Max {
		selected = selected[:options.Max]
	}
	summary.SubjectsSelected = len(selected)
	if len(selected) > 0 && service.Runner == nil {
		return summary, errors.New("brew runner is required for pending subjects")
	}
	concurrency := service.Settings.Concurrency
	if concurrency == 0 {
		concurrency = defaultConcurrency
	}
	if concurrency < 1 {
		return summary, errors.New("brew concurrency must be at least 1")
	}
	batchSize := service.Settings.BatchSize
	if batchSize == 0 {
		batchSize = defaultBatchSize
	}
	if batchSize < 1 {
		return summary, errors.New("brew batch size must be at least 1")
	}
	progress := &brewProgress{display: display, workers: concurrency}
	progress.start()
	cache := newFeedstockCache()
	results := make(chan subjectRunResult, len(selected))
	pool := llmWorkerPool{runner: service.Runner, slots: make(chan struct{}, concurrency)}
	var subjects sync.WaitGroup
	for _, subject := range selected {
		subjects.Add(1)
		go func() {
			defer subjects.Done()
			results <- service.processSubject(ctx, cache, pool, progress, subject, batchSize)
		}()
	}
	go func() {
		subjects.Wait()
		close(results)
	}()
	var usage agent.Usage
	completed := 0
	for result := range results {
		completed++
		usage.Add(result.usage)
		diagnostic.Add(&summary.Warnings, display, result.warnings...)
		if result.changed {
			summary.ChangedSubjects = append(summary.ChangedSubjects, result.subject)
		}
		if result.err != nil {
			summary.SubjectsFailed++
			summary.Failures = append(summary.Failures, SubjectFailure{
				Subject: result.subject, Reason: result.err.Error(),
			})
			display.Errorf("Brewing failed · %s · %v", result.subject, result.err)
		} else {
			summary.SubjectsProcessed++
			display.Verbosef("Brewed %s", result.subject)
		}
	}
	slices.Sort(summary.ChangedSubjects)
	slices.SortFunc(summary.Failures, func(left, right SubjectFailure) int {
		return strings.Compare(left.Subject, right.Subject)
	})
	summary.SubjectsPending = len(allSubjects) - summary.SubjectsProcessed
	summary.Usage = agent.NewUsageReport(service.Settings.Backend, service.Settings.Model, usage)
	display.Complete(fmt.Sprintf(
		"Brewing complete · %d/%d subjects · %s",
		completed, len(selected), agent.FormatUsage(usage),
	))
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	if service.SearchIndex != nil && len(summary.ChangedSubjects) > 0 {
		warnings, syncErr := service.SearchIndex.Sync(ctx)
		diagnostic.Add(&summary.Warnings, display, warnings...)
		if syncErr != nil {
			diagnostic.Add(&summary.Warnings, display,
				diagnostic.FromError("search index", syncErr),
			)
		}
	}
	return summary, nil
}

func (service Service) processSubject(
	ctx context.Context,
	cache *feedstockCache,
	pool llmWorkerPool,
	progress *brewProgress,
	subject string,
	batchSize int,
) (result subjectRunResult) {
	result.subject = subject
	release := func() error { return nil }
	if service.Claimer != nil {
		var err error
		release, err = service.Claimer.Claim(ctx, subject)
		if err != nil {
			result.err = err
			return result
		}
	}
	defer func() {
		if err := release(); result.err == nil && err != nil {
			result.err = err
		}
	}()
	snapshot, warnings, err := loadSubjectSnapshot(service.Repository, cache, subject)
	result.warnings = append(result.warnings, warnings...)
	if err != nil {
		result.err = err
		return result
	}
	if len(snapshot.Inputs) == 0 {
		return result
	}
	resources, warnings, err := loadPromptResources(service.Repository, snapshot.Subject)
	result.warnings = append(result.warnings, warnings...)
	if err != nil {
		result.err = err
		return result
	}

	batches := make([][]domain.KnowledgeRecord, 0, (len(snapshot.Inputs)+batchSize-1)/batchSize)
	for start := 0; start < len(snapshot.Inputs); start += batchSize {
		batches = append(batches, snapshot.Inputs[start:min(start+batchSize, len(snapshot.Inputs))])
	}
	progress.expectBatches(len(batches))
	outcomes := make([]chan batchPlans, len(batches))
	for index := range batches {
		outcomes[index] = make(chan batchPlans, 1)
	}
	// batchSlots bounds how far Phase 1 may run ahead: a batch is admitted only
	// once an earlier batch has been committed, so Phase 1 cannot occupy every
	// LLM slot while nothing reaches a commit.
	batchSlots := make(chan struct{}, max(1, pool.limit()))
	batchJobs := make(chan int)
	var workers sync.WaitGroup
	for range max(1, min(pool.limit(), len(batches))) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range batchJobs {
				outcomes[index] <- service.planBatch(
					ctx, pool, resources, progress, batches[index], snapshot,
				)
			}
		}()
	}
	go func() {
		defer close(batchJobs)
		for index := range batches {
			batchSlots <- struct{}{}
			batchJobs <- index
		}
	}()

	var failures []error
	for index := range batches {
		outcome := <-outcomes[index]
		result.usage.Add(outcome.usage)
		if outcome.failure != nil {
			failures = append(failures, outcome.failure)
		}
		for _, groupResult := range outcome.groups {
			planned := <-groupResult
			result.usage.Add(planned.usage)
			progress.finishGroup(planned.usage)
			if planned.err != nil {
				failures = append(failures, planned.err)
				continue
			}
			originalPlan := planned.value
			plan := originalPlan
			committed := false
			var groupFailure error
			for attempt := 0; attempt < 2; attempt++ {
				changes, applyErr := commitGroupPlan(
					ctx, service.Repository, resources, plan, snapshot.Records,
				)
				if !errors.Is(applyErr, errPhase3TargetChanged) {
					if applyErr == nil {
						for id, record := range changes {
							snapshot.Records[id] = record
						}
						progress.commitGroup(agent.Usage{})
						committed = true
						result.changed = true
					} else {
						groupFailure = applyErr
					}
					break
				}
				if attempt == 1 {
					groupFailure = errPhase3TargetChanged
					break
				}
				replanned, replanUsage, replanErr := evaluatePhase3(
					ctx, pool, service.Candidates, resources, originalPlan,
					domain.KnowledgeHeadsBySubject(snapshot.Records, snapshot.Subject),
				)
				result.usage.Add(replanUsage)
				progress.addUsage(replanUsage)
				if replanErr != nil {
					groupFailure = fmt.Errorf("phase 3 reevaluation: %w", replanErr)
					break
				}
				plan = replanned
			}
			if !committed && groupFailure != nil {
				failures = append(failures, groupFailure)
			}
		}
		progress.finishBatch()
		<-batchSlots
	}
	workers.Wait()
	result.err = errors.Join(failures...)
	return result
}

// planGroup keeps one semantic group on one worker for Phase 2 and Phase 3.
func (service Service) planGroup(
	ctx context.Context,
	pool llmWorkerPool,
	resources promptResources,
	group semanticGroup,
	heads []domain.KnowledgeRecord,
) phaseRunResult[groupPlan] {
	base, phase2Usage, err := buildPhase2Plan(ctx, pool, resources, group)
	if err != nil {
		return phaseRunResult[groupPlan]{
			usage: phase2Usage, err: fmt.Errorf("phase 2: %w", err),
		}
	}
	plan, phase3Usage, err := evaluatePhase3(
		ctx, pool, service.Candidates, resources, base, heads,
	)
	phase2Usage.Add(phase3Usage)
	if err != nil {
		err = fmt.Errorf("phase 3: %w", err)
	}
	return phaseRunResult[groupPlan]{value: plan, usage: phase2Usage, err: err}
}

type batchPlans struct {
	usage   agent.Usage
	failure error
	groups  []chan phaseRunResult[groupPlan]
}

// planBatch runs Phase 1 for one batch and then starts Phase 2 and Phase 3 for
// every semantic group that batch produced. Groups run concurrently, and their
// results reach the caller in stable-key order so commits stay ordered.
func (service Service) planBatch(
	ctx context.Context,
	pool llmWorkerPool,
	resources promptResources,
	progress *brewProgress,
	batch []domain.KnowledgeRecord,
	snapshot SubjectSnapshot,
) batchPlans {
	groups, usage, err := partitionBatch(ctx, pool, resources, batch, snapshot.Digests)
	progress.addUsage(usage)
	if err != nil {
		return batchPlans{usage: usage, failure: fmt.Errorf("phase 1: %w", err)}
	}
	slices.SortFunc(groups, compareSemanticGroups)
	progress.expectGroups(len(groups))
	planned := make([]chan phaseRunResult[groupPlan], len(groups))
	for position := range groups {
		planned[position] = make(chan phaseRunResult[groupPlan], 1)
		go func() {
			planned[position] <- service.planGroup(
				ctx, pool, resources, groups[position], snapshot.Heads,
			)
		}()
	}
	return batchPlans{usage: usage, groups: planned}
}

func compareSemanticGroups(left, right semanticGroup) int {
	if compared := domain.CompareFeedstocks(left.Inputs[0].Established, right.Inputs[0].Established); compared != 0 {
		return compared
	}
	return strings.Compare(left.StableKey, right.StableKey)
}

// partitionDefinedSubjects keeps Subjects that masters/subjects still defines and
// reports the rest. Brew would otherwise select an undefined Subject, spend every
// phase on it, and only fail inside the commit where the Domain validates it.
func partitionDefinedSubjects(
	documents []KnowledgeDocument,
	subjects []domain.MasterEntry,
) ([]string, []diagnostic.Warning) {
	defined := make(map[string]struct{}, len(subjects))
	for _, entry := range subjects {
		defined[domain.MasterName(entry.Name)] = struct{}{}
	}
	pending := make(map[string]int)
	for _, document := range documents {
		if document.Knowledge.OrganizedAt != nil {
			continue
		}
		if subject := domain.MasterName(document.Knowledge.Subject); subject != "" {
			pending[subject]++
		}
	}
	names := make([]string, 0, len(pending))
	for subject := range pending {
		names = append(names, subject)
	}
	slices.Sort(names)
	kept := make([]string, 0, len(names))
	var warnings []diagnostic.Warning
	for _, subject := range names {
		if _, exists := defined[subject]; exists {
			kept = append(kept, subject)
			continue
		}
		reason := fmt.Sprintf(
			"subject is not defined in masters/subjects; %d unorganized Knowledge skipped",
			pending[subject],
		)
		warnings = append(warnings, diagnostic.Warning{
			Message: fmt.Sprintf("skipped: %s: %s", subject, reason),
			Path:    subject,
			Reason:  reason,
		})
	}
	return kept, warnings
}

func withKnowledgeTypes(ctx context.Context, dataStore Repository) (context.Context, error) {
	entries, err := dataStore.KnowledgeTypes()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return agent.WithKnowledgeTypes(ctx, names), nil
}
