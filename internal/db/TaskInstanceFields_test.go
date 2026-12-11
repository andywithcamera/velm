package db

import "testing"

func TestInstanceDescription(t *testing.T) {
	def := &TaskDefinition{Description: "Produce a patch artifact on a branch."}

	cases := []struct {
		name   string
		inputs map[string]any
		want   string
	}{
		{"nil inputs falls back to the definition", nil, "Produce a patch artifact on a branch."},
		{"empty body falls back to the definition", map[string]any{"body": "   "}, "Produce a patch artifact on a branch."},
		{"body leads, purpose follows", map[string]any{"body": "Add delta sync to the importer."},
			"Add delta sync to the importer.\n\nProduce a patch artifact on a branch."},
		// The catalogue's order form declares "description", not "body".
		// Reading only body left every order showing the blurb (#398).
		{"description leads, purpose follows", map[string]any{"description": "Homepage 500s."},
			"Homepage 500s.\n\nProduce a patch artifact on a branch."},
		{"description wins over body", map[string]any{"description": "The ask.", "body": "The old ask."},
			"The ask.\n\nProduce a patch artifact on a branch."},
		{"empty description falls back to body", map[string]any{"description": "  ", "body": "The old ask."},
			"The old ask.\n\nProduce a patch artifact on a branch."},
		{"non-string body is ignored", map[string]any{"body": 42}, "Produce a patch artifact on a branch."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := instanceDescription(def, tc.inputs); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}

	if got := instanceDescription(&TaskDefinition{}, map[string]any{"body": "Only the ask."}); got != "Only the ask." {
		t.Fatalf("body without a definition description: got %q", got)
	}
	if got := instanceDescription(&TaskDefinition{}, map[string]any{"description": "Only the ask."}); got != "Only the ask." {
		t.Fatalf("description without a definition description: got %q", got)
	}
	if got := instanceDescription(nil, map[string]any{"body": "x"}); got != "" {
		t.Fatalf("nil definition: got %q", got)
	}
	if got := instanceDescription(&TaskDefinition{}, nil); got != "" {
		t.Fatalf("nothing to say should stay empty, got %q", got)
	}
}

func TestInstancePriority(t *testing.T) {
	cases := []struct {
		inputs map[string]any
		want   string
	}{
		{nil, "medium"},
		{map[string]any{"priority": "high"}, "high"},
		{map[string]any{"priority": "  HIGH  "}, "high"},
		{map[string]any{"priority": "very_high"}, "very_high"},
		// Unknown values would violate chk_base_task_priority and fail the
		// whole spawn, so they fall back instead.
		{map[string]any{"priority": "urgent"}, "medium"},
		{map[string]any{"priority": 3}, "medium"},
	}
	for _, tc := range cases {
		if got := instancePriority(tc.inputs); got != tc.want {
			t.Fatalf("inputs %v: got %q want %q", tc.inputs, got, tc.want)
		}
	}
}

func TestInstancePlannedStart(t *testing.T) {
	if got := instancePlannedStart(nil); got != nil {
		t.Fatalf("no window_start should leave planned_start_at empty, got %v", got)
	}
	got := instancePlannedStart(map[string]any{"window_start": "2026-11-20T22:00:00Z"})
	if got == nil {
		t.Fatal("RFC3339 window_start was not parsed")
	}
	got = instancePlannedStart(map[string]any{"window_start": "2026-11-20"})
	if got == nil {
		t.Fatal("date-only window_start was not parsed")
	}
	// An unparseable value must not fail the spawn.
	if got := instancePlannedStart(map[string]any{"window_start": "next tuesday"}); got != nil {
		t.Fatalf("garbage window_start should be ignored, got %v", got)
	}
}

func TestDescriptionIsEngineAuthored(t *testing.T) {
	def := &TaskDefinition{Description: "Run the suite against a specific commit."}
	inputs := map[string]any{"description": "Check the release candidate."}
	cases := []struct {
		current string
		want    bool
	}{
		{"", true},
		{"   ", true},
		{"Run the suite against a specific commit.", true},
		{"Run the suite against a specific commit.  ", true},
		// The composition the current inputs produce is still the engine's own
		// text, so a re-bind may refresh it (#398).
		{"Check the release candidate.\n\nRun the suite against a specific commit.", true},
		{"Mine: run only the tenant tests.", false},
	}
	for _, tc := range cases {
		if got := descriptionIsEngineAuthored(tc.current, def, inputs); got != tc.want {
			t.Fatalf("current %q: got %v want %v", tc.current, got, tc.want)
		}
	}
	if !descriptionIsEngineAuthored("", nil, nil) {
		t.Fatal("empty description is always fillable")
	}
	if descriptionIsEngineAuthored("something", nil, nil) {
		t.Fatal("a description with no definition behind it is not the engine's to overwrite")
	}
}

func TestNonNilInputs(t *testing.T) {
	if got := nonNilInputs(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil inputs should normalise to an empty map, got %#v", got)
	}
	in := map[string]any{"a": 1}
	if got := nonNilInputs(in); len(got) != 1 {
		t.Fatalf("existing inputs should pass through, got %#v", got)
	}
}

func TestInstanceAsk(t *testing.T) {
	cases := []struct {
		name   string
		def    *TaskDefinition
		inputs map[string]any
		want   string
	}{
		{"no definition and no input is the intake default", nil, nil, "validate"},
		{"definition ask is inherited", &TaskDefinition{Ask: "test"}, nil, "test"},
		{"explicit input wins over the definition", &TaskDefinition{Ask: "code"}, map[string]any{"ask": "review"}, "review"},
		{"unknown input falls back to the definition", &TaskDefinition{Ask: "code"}, map[string]any{"ask": "nonsense"}, "code"},
		{"unknown definition ask falls back to the default", &TaskDefinition{Ask: "nonsense"}, nil, "validate"},
		{"blank input falls back to the definition", &TaskDefinition{Ask: "design"}, map[string]any{"ask": "  "}, "design"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := InstanceAsk(tc.def, tc.inputs); got != tc.want {
				t.Fatalf("InstanceAsk() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTaskAskLabel(t *testing.T) {
	if got := TaskAskLabel("approval"); got != "Approve" {
		t.Fatalf("TaskAskLabel(approval) = %q, want %q", got, "Approve")
	}
	if got := TaskAskLabel("nonsense"); got != "" {
		t.Fatalf("TaskAskLabel(nonsense) = %q, want empty", got)
	}
}
