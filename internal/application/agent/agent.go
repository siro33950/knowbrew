package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
)

type Task string

const (
	TaskDraw            Task = "draw"
	TaskExtract         Task = "extract"
	TaskBrew            Task = "brew"
	TaskBrewGroup       Task = "brew_group"
	TaskBrewCompare     Task = "brew_compare"
	TaskBrewRelate      Task = "brew_relate"
	TaskDistillSelect   Task = "distill_select"
	TaskDistillGenerate Task = "distill_generate"
)

type ReadState struct {
	AnnotationContext bool
}

type Runner interface {
	Run(context.Context, Task, string, string) (RunResult, error)
}

type RunResult struct {
	Output json.RawMessage
	Usage  Usage
	Reads  ReadState
}

type knowledgeTypesContextKey struct{}

type knowledgeIDChoicesContextKey struct{}

func WithKnowledgeTypes(ctx context.Context, values []string) context.Context {
	return context.WithValue(ctx, knowledgeTypesContextKey{}, append([]string(nil), values...))
}

func KnowledgeTypesFromContext(ctx context.Context) []string {
	values, _ := ctx.Value(knowledgeTypesContextKey{}).([]string)
	return append([]string(nil), values...)
}

func WithKnowledgeIDChoices(ctx context.Context, values []string) context.Context {
	return context.WithValue(ctx, knowledgeIDChoicesContextKey{}, append([]string(nil), values...))
}

func KnowledgeIDChoicesFromContext(ctx context.Context) []string {
	values, _ := ctx.Value(knowledgeIDChoicesContextKey{}).([]string)
	return append([]string(nil), values...)
}

func DecodeResult(data json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("decode structured result: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return fmt.Errorf("decode structured result: multiple JSON values")
		}
		return fmt.Errorf("decode structured result: %w", err)
	}
	return nil
}
