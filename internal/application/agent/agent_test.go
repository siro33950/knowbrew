package agent

import (
	"context"
	"slices"
	"testing"
)

func TestKnowledgeIDChoicesContextCopiesValues(t *testing.T) {
	choices := []string{"kn-first", "kn-second"}
	ctx := WithKnowledgeIDChoices(context.Background(), choices)
	choices[0] = "kn-mutated"

	got := KnowledgeIDChoicesFromContext(ctx)
	if !slices.Equal(got, []string{"kn-first", "kn-second"}) {
		t.Fatalf("choices = %#v", got)
	}
	got[0] = "kn-mutated-again"
	if reread := KnowledgeIDChoicesFromContext(ctx); reread[0] != "kn-first" {
		t.Fatalf("stored choices were mutated: %#v", reread)
	}
}
