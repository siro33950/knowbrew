package brew

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/siro33950/knowbrew/internal/application/diagnostic"
	"github.com/siro33950/knowbrew/internal/domain"
)

type SubjectSnapshot struct {
	Subject string
	Inputs  []domain.KnowledgeRecord
	Heads   []domain.KnowledgeRecord
	Digests map[string]string
}

// feedstockCache keeps establishing Feedstocks for one Brew run. FindFeedstock
// walks the Feedstock tree, and every Subject reads its Knowledge twice, so the
// same lookups would otherwise repeat for each Subject and each phase.
type feedstockCache struct {
	mutex   sync.Mutex
	entries map[string]domain.Feedstock
}

func newFeedstockCache() *feedstockCache {
	return &feedstockCache{entries: make(map[string]domain.Feedstock)}
}

func (cache *feedstockCache) get(repository Repository, id string) (domain.Feedstock, error) {
	cache.mutex.Lock()
	feedstock, cached := cache.entries[id]
	cache.mutex.Unlock()
	if cached {
		return feedstock, nil
	}
	feedstock, err := repository.GetFeedstock(id)
	if err != nil {
		return domain.Feedstock{}, err
	}
	cache.mutex.Lock()
	cache.entries[id] = feedstock
	cache.mutex.Unlock()
	return feedstock, nil
}

type promptKnowledge struct {
	ID         string               `json:"id"`
	Type       domain.KnowledgeType `json:"type"`
	Subject    string               `json:"subject"`
	Statement  string               `json:"statement"`
	Rationale  string               `json:"rationale"`
	Feedstocks []string             `json:"feedstocks,omitempty"`
}

func loadSubjectSnapshot(
	repository Repository,
	cache *feedstockCache,
	subject string,
) (SubjectSnapshot, []diagnostic.Warning, error) {
	subject = domain.MasterName(subject)
	if subject == "" {
		return SubjectSnapshot{}, nil, errors.New("brew subject is required")
	}
	documents, warnings, err := repository.ListKnowledge()
	if err != nil {
		return SubjectSnapshot{}, warnings, err
	}
	records, err := knowledgeRecords(repository, cache, documents, subject)
	if err != nil {
		return SubjectSnapshot{}, warnings, err
	}
	snapshot := SubjectSnapshot{
		Subject: subject, Digests: make(map[string]string),
	}
	for _, document := range documents {
		if domain.MasterName(document.Knowledge.Subject) != subject {
			continue
		}
		record := records[document.Knowledge.ID]
		if document.Knowledge.OrganizedAt == nil {
			snapshot.Inputs = append(snapshot.Inputs, record)
			snapshot.Digests[document.Knowledge.ID] = document.Digest
		}
	}
	slices.SortFunc(snapshot.Inputs, func(left, right domain.KnowledgeRecord) int {
		if compared := domain.CompareFeedstocks(left.Established, right.Established); compared != 0 {
			return compared
		}
		return strings.Compare(left.Knowledge.ID, right.Knowledge.ID)
	})
	snapshot.Heads = domain.KnowledgeHeadsBySubject(records, subject)
	return snapshot, warnings, nil
}

func ApplyOrganization(
	ctx context.Context,
	repository Repository,
	cache *feedstockCache,
	snapshot SubjectSnapshot,
	actions []domain.OrganizationAction,
) (bool, []diagnostic.Warning, error) {
	changed := false
	var warnings []diagnostic.Warning
	err := repository.Transaction(ctx, func(transaction Transaction) error {
		documents, readWarnings, err := repository.ListKnowledge()
		warnings = readWarnings
		if err != nil {
			return err
		}
		byID := make(map[string]KnowledgeDocument, len(documents))
		for _, document := range documents {
			byID[document.Knowledge.ID] = document
		}
		inputs := make([]domain.KnowledgeRecord, 0, len(snapshot.Inputs))
		for _, input := range snapshot.Inputs {
			document, exists := byID[input.Knowledge.ID]
			if !exists || document.Knowledge.OrganizedAt != nil ||
				domain.MasterName(document.Knowledge.Subject) != snapshot.Subject {
				return fmt.Errorf("organization input %s changed after snapshot", input.Knowledge.ID)
			}
			if expected := snapshot.Digests[input.Knowledge.ID]; expected != "" &&
				document.Digest != expected {
				return fmt.Errorf("organization input %s changed after snapshot", input.Knowledge.ID)
			}
			inputs = append(inputs, input)
		}
		records, err := knowledgeRecords(repository, cache, documents, snapshot.Subject)
		if err != nil {
			return err
		}
		types, _, err := repository.LoadMasters("types")
		if err != nil {
			return err
		}
		subjects, _, err := repository.LoadMasters("subjects")
		if err != nil {
			return err
		}
		resolved, err := domain.OrganizeKnowledge(
			inputs,
			records,
			actions,
			domain.NewVocabulary(types, subjects),
			func() string { return "kn-" + uuid.NewString() },
			time.Now().UTC(),
		)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(resolved.Changed))
		for id := range resolved.Changed {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if err := transaction.StageKnowledge(resolved.Changed[id]); err != nil {
				return err
			}
		}
		changed = len(resolved.Changed) > 0
		return nil
	})
	return changed, warnings, err
}

var errPhase3TargetChanged = errors.New("phase 3 target is no longer a current head")

func commitGroupPlan(
	ctx context.Context,
	repository Repository,
	cache *feedstockCache,
	resources promptResources,
	plan groupPlan,
) ([]diagnostic.Warning, error) {
	var warnings []diagnostic.Warning
	err := repository.Transaction(ctx, func(transaction Transaction) error {
		documents, readWarnings, err := repository.ListKnowledge()
		warnings = readWarnings
		if err != nil {
			return err
		}
		byID := make(map[string]KnowledgeDocument, len(documents))
		for _, document := range documents {
			byID[document.Knowledge.ID] = document
		}
		inputs := make([]domain.KnowledgeRecord, 0, len(plan.Group.Inputs))
		for _, snapshotInput := range plan.Group.Inputs {
			document, exists := byID[snapshotInput.Knowledge.ID]
			if !exists || document.Knowledge.OrganizedAt != nil ||
				domain.MasterName(document.Knowledge.Subject) != plan.Group.Subject {
				return fmt.Errorf("organization input %s changed after snapshot", snapshotInput.Knowledge.ID)
			}
			if expected := plan.Group.Digests[snapshotInput.Knowledge.ID]; expected != "" &&
				document.Digest != expected {
				return fmt.Errorf("organization input %s changed after snapshot", snapshotInput.Knowledge.ID)
			}
		}
		records, err := knowledgeRecords(repository, cache, documents, plan.Group.Subject)
		if err != nil {
			return err
		}
		currentHeads := make(map[string]struct{})
		for _, head := range domain.KnowledgeHeadsBySubject(records, plan.Group.Subject) {
			currentHeads[head.Knowledge.ID] = struct{}{}
		}
		for _, operation := range plan.Phase3 {
			targetID := operation.Resolution.KnowledgeIDs[0]
			if _, current := currentHeads[targetID]; !current {
				return errPhase3TargetChanged
			}
		}
		actions := make([]domain.OrganizationAction, 0, len(plan.Group.Inputs))
		generatedIDs := make([]string, 0)
		for _, snapshotInput := range plan.Group.Inputs {
			id := snapshotInput.Knowledge.ID
			input, exists := records[id]
			if !exists {
				return fmt.Errorf("organization input %s is missing", id)
			}
			inputs = append(inputs, input)
			action, exists := plan.Actions[id]
			if !exists {
				return fmt.Errorf("organization plan omits input %s", id)
			}
			actions = append(actions, action)
			if action.Resolution.Kind == domain.ResolutionComplements {
				generatedID := plan.GeneratedIDByInput[id]
				if generatedID == "" {
					return fmt.Errorf("organization input %s has no merged Knowledge ID", id)
				}
				generatedIDs = append(generatedIDs, generatedID)
			}
		}
		idIndex := 0
		now := time.Now().UTC()
		resolved, err := domain.OrganizeKnowledge(
			inputs,
			records,
			actions,
			resources.Vocabulary,
			func() string {
				if idIndex >= len(generatedIDs) {
					return ""
				}
				id := generatedIDs[idIndex]
				idIndex++
				return id
			},
			now,
		)
		if err != nil {
			return err
		}
		working := copyKnowledgeRecords(records)
		changed := make(map[string]domain.KnowledgeRecord, len(resolved.Changed))
		mergeKnowledgeChanges(working, changed, resolved.Changed)
		for _, operation := range plan.Phase3 {
			generatedID := operation.GeneratedID
			phaseResult, err := domain.ResolveOrganizedKnowledge(
				operation.ConclusionID,
				working,
				operation.Resolution,
				resources.Vocabulary,
				func() string { return generatedID },
				now,
			)
			if err != nil {
				return err
			}
			mergeKnowledgeChanges(working, changed, phaseResult.Changed)
		}
		if err := domain.ValidateKnowledgeGraph(working); err != nil {
			return err
		}
		ids := make([]string, 0, len(changed))
		for id := range changed {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if err := transaction.StageKnowledge(changed[id]); err != nil {
				return err
			}
		}
		return nil
	})
	return warnings, err
}

func copyKnowledgeRecords(
	source map[string]domain.KnowledgeRecord,
) map[string]domain.KnowledgeRecord {
	result := make(map[string]domain.KnowledgeRecord, len(source))
	for id, record := range source {
		record.Knowledge.Feedstocks = append([]string(nil), record.Knowledge.Feedstocks...)
		record.Knowledge.Supersedes = append([]string(nil), record.Knowledge.Supersedes...)
		result[id] = record
	}
	return result
}

func mergeKnowledgeChanges(
	working,
	changed map[string]domain.KnowledgeRecord,
	updates map[string]domain.KnowledgeRecord,
) {
	for id, record := range updates {
		working[id] = record
		changed[id] = record
	}
}

func knowledgeRecords(
	repository Repository,
	cache *feedstockCache,
	documents []KnowledgeDocument,
	subject string,
) (map[string]domain.KnowledgeRecord, error) {
	records := make(map[string]domain.KnowledgeRecord, len(documents))
	for _, document := range documents {
		if domain.MasterName(document.Knowledge.Subject) != subject {
			continue
		}
		record := domain.KnowledgeRecord{
			Knowledge: document.Knowledge, Statement: document.Statement, Rationale: document.Rationale,
		}
		feedstock, err := cache.get(repository, document.Knowledge.EstablishedBy)
		if err != nil {
			return nil, fmt.Errorf(
				"read establishing feedstock %s for %s: %w",
				document.Knowledge.EstablishedBy, document.Knowledge.ID, err,
			)
		}
		record.Established = feedstock
		records[document.Knowledge.ID] = record
	}
	return records, nil
}
