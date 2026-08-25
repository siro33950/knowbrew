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
	allSubjects := pendingSubjects(documents)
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
	display.Start(fmt.Sprintf(
		"Brewing · 0/%d subjects · %d workers · %s",
		len(selected), concurrency, agent.FormatUsage(agent.Usage{}),
	))
	cache := newFeedstockCache()
	results := make(chan subjectRunResult, len(selected))
	pool := llmWorkerPool{runner: service.Runner, slots: make(chan struct{}, concurrency)}
	var subjects sync.WaitGroup
	for _, subject := range selected {
		subjects.Add(1)
		go func() {
			defer subjects.Done()
			results <- service.processSubject(ctx, cache, pool, subject, batchSize)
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
		display.Update(fmt.Sprintf(
			"Brewing · %d/%d subjects · %d workers · %s",
			completed, len(selected), concurrency, agent.FormatUsage(usage),
		))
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

	batchCount := (len(snapshot.Inputs) + batchSize - 1) / batchSize
	batchResults := make(chan phaseRunResult[[]semanticGroup], batchCount)
	var batches sync.WaitGroup
	for start := 0; start < len(snapshot.Inputs); start += batchSize {
		end := min(start+batchSize, len(snapshot.Inputs))
		batch := append([]domain.KnowledgeRecord(nil), snapshot.Inputs[start:end]...)
		batches.Add(1)
		go func() {
			defer batches.Done()
			groups, usage, err := partitionBatch(ctx, pool, resources, batch, snapshot.Digests)
			batchResults <- phaseRunResult[[]semanticGroup]{value: groups, usage: usage, err: err}
		}()
	}
	go func() {
		batches.Wait()
		close(batchResults)
	}()
	var groups []semanticGroup
	var failures []error
	for batch := range batchResults {
		result.usage.Add(batch.usage)
		if batch.err != nil {
			failures = append(failures, fmt.Errorf("phase 1: %w", batch.err))
			continue
		}
		groups = append(groups, batch.value...)
	}
	slices.SortFunc(groups, compareSemanticGroups)

	planResults := make(chan phaseRunResult[groupPlan], len(groups))
	var planners sync.WaitGroup
	for _, group := range groups {
		planners.Add(1)
		go func() {
			defer planners.Done()
			base, phase2Usage, err := buildPhase2Plan(ctx, pool, resources, group)
			if err != nil {
				planResults <- phaseRunResult[groupPlan]{usage: phase2Usage, err: fmt.Errorf("phase 2: %w", err)}
				return
			}
			plan, phase3Usage, err := evaluatePhase3(
				ctx, pool, service.Candidates, resources, base, snapshot.Heads,
			)
			phase2Usage.Add(phase3Usage)
			if err != nil {
				err = fmt.Errorf("phase 3: %w", err)
			}
			planResults <- phaseRunResult[groupPlan]{value: plan, usage: phase2Usage, err: err}
		}()
	}
	go func() {
		planners.Wait()
		close(planResults)
	}()
	var plans []groupPlan
	for planned := range planResults {
		result.usage.Add(planned.usage)
		if planned.err != nil {
			failures = append(failures, planned.err)
			continue
		}
		plans = append(plans, planned.value)
	}
	slices.SortFunc(plans, func(left, right groupPlan) int {
		return compareSemanticGroups(left.Group, right.Group)
	})

	for _, originalPlan := range plans {
		plan := originalPlan
		committed := false
		var groupFailure error
		for attempt := 0; attempt < 2; attempt++ {
			applyWarnings, applyErr := commitGroupPlan(
				ctx, service.Repository, cache, resources, plan,
			)
			result.warnings = append(result.warnings, applyWarnings...)
			if !errors.Is(applyErr, errPhase3TargetChanged) {
				if applyErr == nil {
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
			current, reloadWarnings, reloadErr := loadSubjectSnapshot(
				service.Repository, cache, snapshot.Subject,
			)
			result.warnings = append(result.warnings, reloadWarnings...)
			if reloadErr != nil {
				groupFailure = reloadErr
				break
			}
			replanned, replanUsage, replanErr := evaluatePhase3(
				ctx, pool, service.Candidates, resources, originalPlan, current.Heads,
			)
			result.usage.Add(replanUsage)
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
	result.err = errors.Join(failures...)
	return result
}

func compareSemanticGroups(left, right semanticGroup) int {
	if compared := domain.CompareFeedstocks(left.Inputs[0].Established, right.Inputs[0].Established); compared != 0 {
		return compared
	}
	return strings.Compare(left.StableKey, right.StableKey)
}

func pendingSubjects(documents []KnowledgeDocument) []string {
	seen := make(map[string]struct{})
	for _, document := range documents {
		if document.Knowledge.OrganizedAt != nil {
			continue
		}
		subject := domain.MasterName(document.Knowledge.Subject)
		if subject != "" {
			seen[subject] = struct{}{}
		}
	}
	result := make([]string, 0, len(seen))
	for subject := range seen {
		result = append(result, subject)
	}
	slices.Sort(result)
	return result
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
