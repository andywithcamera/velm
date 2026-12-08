package db

import (
	"strings"
	"time"
)

// Instance field seeding: values a spawned task should carry from its
// definition and from the request that started it.
//
// Evidence (live instance, 2026-11-11): of 45 definition-spawned tasks,
// 0 had a description, 0 had a due or planned start, and only 3 had an
// assignee. Description is the one the engine can fill with no product
// decisions: every definition already carries one, and a doer opening a
// blank form has no idea what "Run Tests" is meant to produce.

// defaultTaskPriority mirrors base_task.priority's default ('medium').
const defaultTaskPriority = "medium"

// taskPriorityChoices mirrors the base_task.priority choices in the base
// app definition. An input outside this set would violate
// chk_base_task_priority and fail the spawn outright, so unknown values
// fall back to the default instead of breaking the pipeline.
var taskPriorityChoices = map[string]bool{
	"very_low":  true,
	"low":       true,
	"medium":    true,
	"high":      true,
	"very_high": true,
}

// instanceDescription composes what the doer reads. The requester's own
// words come first because they are specific to this instance; the
// definition's description follows because it states the standing purpose.
// Neither replaces the other, and with neither we return "" rather than
// invent text.
//
// The ask has two names because two producers write it. The catalogue's order
// form declares an input called description; a spawn from a GitHub issue
// passes body (#226). Reading only body meant every catalogue order carried
// the definition's blurb and dropped what the requester actually typed — the
// text was stored as input.description and shown nowhere (#398).
func instanceDescription(def *TaskDefinition, inputs map[string]any) string {
	if def == nil {
		return ""
	}
	ask := strings.TrimSpace(inputStringValue(inputs, "description"))
	if ask == "" {
		ask = strings.TrimSpace(inputStringValue(inputs, "body"))
	}
	purpose := strings.TrimSpace(def.Description)
	switch {
	case ask != "" && purpose != "":
		return ask + "\n\n" + purpose
	case ask != "":
		return ask
	default:
		return purpose
	}
}

// descriptionIsEngineAuthored reports whether the current description may
// be overwritten when a task's inputs are re-bound at promotion. A
// description a human has rewritten is left alone.
//
// The engine composes description as ask + purpose, so both the bare purpose
// and the composition the current inputs would produce count as its own text.
// Comparing against the purpose alone would freeze every description written
// since #398: the composed value never equals it, so the refresh would stop
// happening and a re-bound task would keep the first branch's ask.
func descriptionIsEngineAuthored(current string, def *TaskDefinition, inputs map[string]any) bool {
	trimmed := strings.TrimSpace(current)
	if trimmed == "" {
		return true
	}
	if def == nil {
		return false
	}
	if trimmed == strings.TrimSpace(def.Description) {
		return true
	}
	return trimmed == strings.TrimSpace(instanceDescription(def, inputs))
}

// instancePriority resolves the priority column from request inputs.
func instancePriority(inputs map[string]any) string {
	p := strings.ToLower(strings.TrimSpace(inputStringValue(inputs, "priority")))
	if taskPriorityChoices[p] {
		return p
	}
	return defaultTaskPriority
}

// instancePlannedStart reads the scheduling input that definitions such as
// deployment_scheduling declare (window_start). Until #269 lands there is
// no duration field, so due_at is deliberately left alone: inventing a
// deadline would be worse than an empty one. An unparseable value is
// ignored rather than failing the spawn.
func instancePlannedStart(inputs map[string]any) any {
	raw := strings.TrimSpace(inputStringValue(inputs, "window_start"))
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts
		}
	}
	return nil
}

// nonNilInputs normalises a nil input map. Spawning from the catalog
// passed nil, which serialised as "inputs": null — a different type from
// the {} every script expects when it does input.variables.inputs ||
// {} (and what $inputs.x scope resolution walks).
func nonNilInputs(inputs map[string]any) map[string]any {
	if inputs == nil {
		return map[string]any{}
	}
	return inputs
}

func inputStringValue(inputs map[string]any, key string) string {
	if inputs == nil {
		return ""
	}
	value, ok := inputs[key]
	if !ok || value == nil {
		return ""
	}
	// Text inputs only: a number in "body" is a caller bug, not prose.
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

// taskAskLabels is the human wording for each ask value. A card showing
// "approval" instead of "Approve" still makes the reader translate.
var taskAskLabels = map[string]string{
	"validate":    "Validate",
	"requirement": "Write requirements",
	"approval":    "Approve",
	"design":      "Design",
	"code":        "Code",
	"review":      "Review",
	"test":        "Test",
	"deploy":      "Deploy",
	"decide":      "Decide",
	"other":       "Other",
}

// DefaultTaskAsk is what a task asks when nothing says otherwise: the
// intake path asks someone to check that the request itself is sound.
const DefaultTaskAsk = "validate"

// InstanceAsk resolves what the spawned task asks of its doer. An explicit
// input wins (the requester may know the ask), then the definition's own
// ask, then the intake default. Unknown values fall back rather than
// violating chk_base_task_ask and failing the whole spawn.
func InstanceAsk(def *TaskDefinition, inputs map[string]any) string {
	if ask := strings.TrimSpace(inputStringValue(inputs, "ask")); taskAskLabels[ask] != "" {
		return ask
	}
	if def != nil {
		if ask := strings.TrimSpace(def.Ask); taskAskLabels[ask] != "" {
			return ask
		}
	}
	return DefaultTaskAsk
}

// TaskAskLabel is the display label for an ask value, empty when unknown so
// a caller can fall back to something else.
func TaskAskLabel(ask string) string {
	return taskAskLabels[strings.TrimSpace(ask)]
}
