package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	brewapp "github.com/siro33950/knowbrew/internal/application/brew"
	searchapp "github.com/siro33950/knowbrew/internal/application/search"
	"github.com/siro33950/knowbrew/internal/domain"
)

var _ brewapp.CandidateFinder = Gateway{}

func TestGatewaySynchronizesAndSearchesVectors(t *testing.T) {
	dataStore := newStore(t)
	feedstock := writeFeedstock(
		t, dataStore, "claude-session-t000001", time.Now().UTC(), "deployment rollback policy",
	)
	writeKnowledge(
		t, dataStore, "rollback-knowledge", feedstock.ID,
		domain.StatusActive, "deployments must support rollback",
	)
	service := searchapp.Service{Gateway: Gateway{Store: dataStore, Encoder: semanticFakeEncoder{}}}
	response, err := service.Search(context.Background(), searchapp.Options{
		Target: searchapp.TargetKnowledge, Keywords: []string{"undo a release"}, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Results) != 1 || response.Results[0].ID != "rollback-knowledge" {
		t.Fatalf("semantic response = %#v", response)
	}
	status, _, err := service.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.SemanticEnabled || status.Vectors != 2 || status.Unsynchronized != 0 {
		t.Fatalf("status = %#v", status)
	}
}

func TestGatewayStatusReportsUnindexedFilesWithoutCreatingVectorDatabase(t *testing.T) {
	dataStore := newStore(t)
	writeFeedstock(t, dataStore, "fs-unindexed", time.Now().UTC(), "unindexed summary")
	gateway := Gateway{Store: dataStore, Encoder: semanticFakeEncoder{}}
	status, _, err := gateway.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Documents != 0 || status.Vectors != 0 || status.Unsynchronized != 1 {
		t.Fatalf("unindexed status = %#v", status)
	}
	if _, err := os.Stat(gateway.vectorPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created vector database: %v", err)
	}
}

func TestGatewaySearchReportsExactTotalBeyondRankingDepth(t *testing.T) {
	dataStore := newStore(t)
	now := time.Now().UTC()
	for index := range 73 {
		writeFeedstock(
			t, dataStore, fmt.Sprintf("fs-total-%03d", index),
			now.Add(time.Duration(index)*time.Second), "needle in every summary",
		)
	}
	service := searchapp.Service{Gateway: Gateway{Store: dataStore, Encoder: semanticFakeEncoder{}}}
	for _, mode := range []searchapp.Mode{searchapp.ModeText, searchapp.ModeHybrid, searchapp.ModeVector} {
		response, err := service.Search(context.Background(), searchapp.Options{
			Target: searchapp.TargetFeedstock, Keywords: []string{"needle"},
			Mode: mode, Limit: 20, MaxTokens: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		if response.Total != 73 || response.Returned != 20 || !response.HasMore {
			t.Fatalf("%s response = %#v", mode, response)
		}
	}
}

func TestGatewayTextUsesTrigramORAndShortFallbackRanking(t *testing.T) {
	dataStore := newStore(t)
	base := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	writeFeedstock(t, dataStore, "fs-fts", base, "rollback policy")
	writeFeedstock(t, dataStore, "fs-fallback-one", base.Add(3*time.Second), "Go tooling")
	writeFeedstock(t, dataStore, "fs-fallback-two", base.Add(time.Second), "Go and AI tooling")
	writeFeedstock(t, dataStore, "fs-unmatched", base.Add(4*time.Second), "unrelated")
	gateway := Gateway{Store: dataStore}
	if _, _, err := gateway.Synchronize(context.Background(), false); err != nil {
		t.Fatal(err)
	}

	ranked, err := gateway.Text(context.Background(), searchapp.Options{
		Target: searchapp.TargetFeedstock, Keywords: []string{"rollback", "Go", "AI"},
	}, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"fs-fts", "fs-fallback-two", "fs-fallback-one"}
	if len(ranked) != len(want) {
		t.Fatalf("ranked IDs = %#v", ranked)
	}
	for index, id := range want {
		if ranked[index].ID != id || ranked[index].Rank != index+1 {
			t.Fatalf("ranked ID %d = %#v, want %q", index, ranked[index], id)
		}
	}
	options := searchapp.Options{
		Target: searchapp.TargetFeedstock, Keywords: []string{"rollback", "Go", "AI"},
	}
	count, err := gateway.textCount(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if count != len(want) {
		t.Fatalf("text count = %d, want %d", count, len(want))
	}
	matching, err := gateway.textMatchingIDs(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if len(matching) != len(want) {
		t.Fatalf("matching IDs = %#v", matching)
	}
	for _, id := range want {
		if _, exists := matching[id]; !exists {
			t.Fatalf("matching IDs do not contain %q: %#v", id, matching)
		}
	}
}

func TestMergeCandidateRanksUsesSpecifiedOrder(t *testing.T) {
	textRanked := []searchapp.RankedID{
		{ID: "b", Rank: 1},
		{ID: "a", Rank: 2},
		{ID: "d", Rank: 3},
	}
	vectorRanked := []searchapp.RankedID{
		{ID: "a", Rank: 1},
		{ID: "c", Rank: 1},
		{ID: "b", Rank: 3},
	}
	if got, want := fmt.Sprint(mergeCandidateRanks(textRanked, vectorRanked)), "[b a c d]"; got != want {
		t.Fatalf("merged candidates = %s, want %s", got, want)
	}
}

func TestCandidateFinderUsesOnlyProvidedSubjectHeadsAndIgnoresIndexStatus(t *testing.T) {
	dataStore := newStore(t)
	source := writeFeedstock(t, dataStore, "fs-candidates", time.Now().UTC(), "candidate source")
	for id, claim := range map[string]string{
		"text-head":         "alphamarker text candidate",
		"vector-head":       "betavector semantic candidate",
		"both-head":         "alphamarker betavector candidate",
		"status-head":       "alphamarker status candidate",
		"excluded-head":     "alphamarker excluded candidate",
		"different-subject": "alphamarker other subject candidate",
	} {
		path := writeKnowledge(t, dataStore, id, source.ID, domain.StatusActive, claim)
		if id == "different-subject" {
			knowledge, body, err := dataStore.ReadKnowledge(path)
			if err != nil {
				t.Fatal(err)
			}
			knowledge.Subject = "other-subject"
			if err := writeKnowledgeForTest(path, knowledge, body); err != nil {
				t.Fatal(err)
			}
		}
	}
	gateway := Gateway{Store: dataStore, Encoder: candidateBranchEncoder{}}
	if _, _, err := gateway.Synchronize(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	database, err := openIndex(context.Background(), filepath.Join(
		dataStore.Root, ".knowbrew", "state", "index.sqlite",
	))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE documents SET status=? WHERE kind=? AND id=?`,
		string(domain.StatusSuperseded), string(TargetKnowledge), "status-head"); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	ids, err := gateway.FindCandidates(
		context.Background(),
		"subject",
		"alphamarker",
		10,
		[]string{"text-head", "vector-head", "both-head", "status-head", "different-subject"},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"text-head": true, "vector-head": true, "both-head": true, "status-head": true,
	}
	if len(ids) != len(want) {
		t.Fatalf("candidate IDs = %#v", ids)
	}
	for _, id := range ids {
		if !want[id] {
			t.Fatalf("unexpected candidate %q in %#v", id, ids)
		}
	}
}

func TestCandidateFinderFallsBackToTextWhenVectorIsUnavailable(t *testing.T) {
	dataStore := newStore(t)
	source := writeFeedstock(t, dataStore, "fs-fallback", time.Now().UTC(), "candidate source")
	writeKnowledge(t, dataStore, "text-head", source.ID, domain.StatusActive, "alphamarker text candidate")
	textOnly := Gateway{Store: dataStore}
	if _, _, err := textOnly.Synchronize(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	vectorReady := Gateway{Store: dataStore, Encoder: candidateBranchEncoder{}}
	if _, _, err := vectorReady.Synchronize(context.Background(), false); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name    string
		gateway Gateway
	}{
		{name: "disabled", gateway: textOnly},
		{
			name: "query failure",
			gateway: Gateway{Store: dataStore, Encoder: candidateQueryFailingEncoder{
				candidateBranchEncoder: candidateBranchEncoder{},
			}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ids, err := test.gateway.FindCandidates(
				context.Background(), "subject", "alphamarker", 200, []string{"text-head"},
			)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(ids) != "[text-head]" {
				t.Fatalf("candidate IDs = %#v", ids)
			}
		})
	}

	if err := os.Remove(vectorReady.vectorPath()); err != nil {
		t.Fatal(err)
	}
	ids, err := vectorReady.FindCandidates(
		context.Background(), "subject", "alphamarker", 200, []string{"text-head"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids) != "[text-head]" {
		t.Fatalf("missing vector database fallback = %#v", ids)
	}
}

func TestCandidateFinderKeepsEachBranchTop200BeforeUnion(t *testing.T) {
	dataStore := newStore(t)
	source := writeFeedstock(t, dataStore, "fs-branch-limits", time.Now().UTC(), "candidate source")
	allIDs := make([]string, 0, 410)
	for index := range 205 {
		id := fmt.Sprintf("text-%03d", index)
		writeKnowledge(t, dataStore, id, source.ID, domain.StatusActive,
			fmt.Sprintf("alphamarker candidate %03d", index))
		allIDs = append(allIDs, id)
	}
	for index := range 205 {
		id := fmt.Sprintf("vector-%03d", index)
		writeKnowledge(t, dataStore, id, source.ID, domain.StatusActive,
			fmt.Sprintf("betavector candidate %03d", index))
		allIDs = append(allIDs, id)
	}
	gateway := Gateway{Store: dataStore, Encoder: candidateBranchEncoder{}}
	if _, _, err := gateway.Synchronize(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	ids, err := gateway.FindCandidates(
		context.Background(), "subject", "alphamarker", 200, allIDs,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 400 {
		t.Fatalf("candidate count = %d, want 400", len(ids))
	}
	var textCount, vectorCount int
	for _, id := range ids {
		switch {
		case strings.HasPrefix(id, "text-"):
			textCount++
		case strings.HasPrefix(id, "vector-"):
			vectorCount++
		default:
			t.Fatalf("unexpected candidate ID %q", id)
		}
	}
	if textCount != 200 || vectorCount != 200 {
		t.Fatalf("branch counts text=%d vector=%d", textCount, vectorCount)
	}
}

func TestOpenVectorIndexReadOnlyRejectsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vectors.sqlite")
	database, err := openVectorIndex(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureVectorSchema(context.Background(), database, semanticFakeEncoder{}, false); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	readOnly, err := openVectorIndexReadOnly(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readOnly.Close() }()
	if _, err := readOnly.Exec(`INSERT INTO vector_metadata(key,value) VALUES('write','forbidden')`); err == nil {
		t.Fatal("read-only vector index accepted a write")
	}
}

func TestGatewayRebuildReplacesCorruptVectorDatabase(t *testing.T) {
	dataStore := newStore(t)
	writeFeedstock(t, dataStore, "fs-rebuild", time.Now().UTC(), "rebuild summary")
	gateway := Gateway{Store: dataStore, Encoder: semanticFakeEncoder{}}
	path := gateway.vectorPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, _, err := gateway.Synchronize(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if report.Embedded != 1 {
		t.Fatalf("rebuild report = %#v", report)
	}
}

func TestVectorIndexEmbedsOnlyRepresentativeTextPerKind(t *testing.T) {
	dataStore := newStore(t)
	now := time.Now().UTC()
	hidden := domain.Feedstock{
		Schema: domain.SchemaVersion, ID: "a-hidden-feedstock", TurnID: "turn-hidden",
		Session:   domain.SessionRef{ID: "session"},
		Timestamp: now, Agent: "claude", Summary: "weather forecast",
		Types:     []domain.KnowledgeType{"property"},
		DraftedAt: benchmarkTime(now),
	}
	if err := dataStore.WriteFeedstock(hidden); err != nil {
		t.Fatal(err)
	}
	real := writeFeedstock(t, dataStore, "z-real-feedstock", now.Add(time.Second), "rollback policy")
	hiddenPath := writeKnowledge(
		t, dataStore, "a-hidden-knowledge", hidden.ID,
		domain.StatusActive, "weather forecast",
	)
	knowledge, _, err := dataStore.ReadKnowledge(hiddenPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeKnowledgeForTest(hiddenPath, knowledge,
		"## Claim\n\nweather forecast\n\n## Rationale\n\nrollback appears only in the rationale"); err != nil {
		t.Fatal(err)
	}
	writeKnowledge(
		t, dataStore, "z-real-knowledge", real.ID,
		domain.StatusActive, "rollback policy",
	)
	writeDistilledDocumentFile(t, dataStore, "a-hidden-doc", "concept",
		"# hidden\n\nweather forecast\n\nrollback appears only in a later paragraph.\n")
	writeDistilledDocumentFile(t, dataStore, "z-real-doc", "concept",
		"# real\n\nrollback policy\n")
	service := searchapp.Service{Gateway: Gateway{Store: dataStore, Encoder: semanticFakeEncoder{}}}
	for _, test := range []struct {
		target searchapp.Target
		want   string
	}{
		{target: searchapp.TargetKnowledge, want: "z-real-knowledge"},
		{target: searchapp.TargetFeedstock, want: "z-real-feedstock"},
		{target: searchapp.TargetDocument, want: "z-real-doc/concept"},
	} {
		response, err := service.Search(context.Background(), searchapp.Options{
			Target: test.target, Keywords: []string{"undo a release"},
			Mode: searchapp.ModeVector, Limit: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(response.Results) != 1 || response.Results[0].ID != test.want {
			t.Fatalf("%s vector response = %#v", test.target, response)
		}
		if test.target == searchapp.TargetFeedstock &&
			(response.Results[0].Agent != "claude" || response.Results[0].Session != "session") {
			t.Fatalf("feedstock search metadata = %#v", response.Results[0])
		}
		if test.target == searchapp.TargetDocument &&
			(response.Results[0].Template != "concept" || response.Results[0].Subject != "z-real-doc") {
			t.Fatalf("document search metadata = %#v", response.Results[0])
		}
	}
	filtered, err := service.Search(context.Background(), searchapp.Options{
		Target: searchapp.TargetKnowledge, Keywords: []string{"undo a release"},
		Subject: "unrelated", Mode: searchapp.ModeVector, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Results) != 0 {
		t.Fatalf("machine filter leaked vector results: %#v", filtered)
	}
}

func TestVectorSyncUpdatesDeletesAndReportsPersistentFailure(t *testing.T) {
	dataStore := newStore(t)
	feedstock := writeFeedstock(t, dataStore, "fs-source", time.Now().UTC(), "source summary")
	path := writeKnowledge(
		t, dataStore, "changing-knowledge", feedstock.ID,
		domain.StatusActive, "original claim",
	)
	good := searchapp.Service{Gateway: Gateway{Store: dataStore, Encoder: semanticFakeEncoder{}}}
	initial, _, err := good.Synchronize(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Embedded != 2 {
		t.Fatalf("initial sync = %#v", initial)
	}
	knowledge, _, err := dataStore.ReadKnowledge(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeKnowledgeForTest(path, knowledge, "## Claim\n\nupdated rollback claim"); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	failing := searchapp.Service{Gateway: Gateway{Store: dataStore, Encoder: failingEncoder{}}}
	if _, _, err := failing.Synchronize(context.Background(), false); err == nil ||
		!strings.Contains(err.Error(), "embedding failed") {
		t.Fatalf("failed sync error = %v", err)
	}
	status, _, err := failing.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status.LastError, "embedding failed") ||
		status.LastSynchronizedAt.IsZero() || status.Unsynchronized != 1 {
		t.Fatalf("status after failed sync = %#v", status)
	}
	updated, _, err := good.Synchronize(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Embedded != 1 {
		t.Fatalf("updated sync = %#v", updated)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	deleted, _, err := good.Synchronize(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Deleted != 1 {
		t.Fatalf("deleted sync = %#v", deleted)
	}
	status, _, err = good.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Vectors != 1 || status.Unsynchronized != 0 || status.LastError != "" {
		t.Fatalf("final status = %#v", status)
	}
}

func TestVectorSyncBatchesLargeIndexesAndResumesAfterFailure(t *testing.T) {
	dataStore := newStore(t)
	now := time.Now().UTC()
	for index := range 130 {
		writeFeedstock(
			t, dataStore, fmt.Sprintf("fs-%03d", index), now.Add(time.Duration(index)*time.Second),
			fmt.Sprintf("summary %03d", index),
		)
	}
	failing := &batchRecordingEncoder{failOnCall: 2}
	service := searchapp.Service{Gateway: Gateway{Store: dataStore, Encoder: failing}}
	if _, _, err := service.Synchronize(context.Background(), false); err == nil ||
		!strings.Contains(err.Error(), "batch failed") {
		t.Fatalf("first sync error = %v", err)
	}
	if fmt.Sprint(failing.batchSizes) != "[64 64]" {
		t.Fatalf("failed batch sizes = %v", failing.batchSizes)
	}
	status, _, err := service.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Vectors != 64 || status.Unsynchronized != 66 {
		t.Fatalf("partial status = %#v", status)
	}

	resuming := &batchRecordingEncoder{}
	resumed, _, err := (searchapp.Service{Gateway: Gateway{
		Store: dataStore, Encoder: resuming,
	}}).Synchronize(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Embedded != 66 || fmt.Sprint(resuming.batchSizes) != "[64 2]" {
		t.Fatalf("resumed sync = %#v, batches = %v", resumed, resuming.batchSizes)
	}
}

type semanticFakeEncoder struct{}

func (semanticFakeEncoder) ID() string     { return "fake-v1" }
func (semanticFakeEncoder) Dimension() int { return 2 }
func (semanticFakeEncoder) Close() error   { return nil }
func (semanticFakeEncoder) EncodeDocuments(_ context.Context, texts []string) ([][]float32, error) {
	result := make([][]float32, len(texts))
	for index, text := range texts {
		result[index] = semanticVector(text)
	}
	return result, nil
}
func (semanticFakeEncoder) EncodeQuery(_ context.Context, text string) ([]float32, error) {
	return semanticVector(text), nil
}

func semanticVector(text string) []float32 {
	text = strings.ToLower(text)
	if strings.Contains(text, "rollback") || strings.Contains(text, "undo") {
		return []float32{1, 0}
	}
	return []float32{0, 1}
}

type candidateBranchEncoder struct{}

func (candidateBranchEncoder) ID() string     { return "candidate-v1" }
func (candidateBranchEncoder) Dimension() int { return 2 }
func (candidateBranchEncoder) Close() error   { return nil }
func (candidateBranchEncoder) EncodeDocuments(
	_ context.Context,
	texts []string,
) ([][]float32, error) {
	result := make([][]float32, len(texts))
	for index, text := range texts {
		if strings.Contains(strings.ToLower(text), "betavector") {
			result[index] = []float32{1, 0}
		} else {
			result[index] = []float32{0, 1}
		}
	}
	return result, nil
}
func (candidateBranchEncoder) EncodeQuery(context.Context, string) ([]float32, error) {
	return []float32{1, 0}, nil
}

type candidateQueryFailingEncoder struct {
	candidateBranchEncoder
}

func (candidateQueryFailingEncoder) EncodeQuery(context.Context, string) ([]float32, error) {
	return nil, errors.New("candidate query embedding failed")
}

type failingEncoder struct{ semanticFakeEncoder }

func (failingEncoder) EncodeDocuments(context.Context, []string) ([][]float32, error) {
	return nil, errors.New("embedding failed")
}

type batchRecordingEncoder struct {
	semanticFakeEncoder
	batchSizes []int
	failOnCall int
}

func (encoder *batchRecordingEncoder) EncodeDocuments(
	ctx context.Context,
	texts []string,
) ([][]float32, error) {
	encoder.batchSizes = append(encoder.batchSizes, len(texts))
	if encoder.failOnCall > 0 && len(encoder.batchSizes) == encoder.failOnCall {
		return nil, errors.New("batch failed")
	}
	return encoder.semanticFakeEncoder.EncodeDocuments(ctx, texts)
}
