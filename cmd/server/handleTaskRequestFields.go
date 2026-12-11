package main

// Task inputs on the record page (#383).
//
// A task's inputs used to reach the doer as a card of prose above the form.
// They are the brief, so they belong in the form: declared inputs render as
// read-only fields with the control each type deserves — a select for a
// choice, a textarea for long text — instead of a flattened bullet list.
//
// These columns are synthetic. They exist for one render and are never written:
// HandleSave only admits real metadata columns, and the template disables them
// so nothing is submitted at all.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"velm/internal/db"
)

// injectTaskRequestFormFields puts the request's inputs at the top of the form
// and returns the widened set. It runs after the security pass, like the
// synthetic password field: inputs are not columns, so field rules neither see
// nor strip them.
func injectTaskRequestFormFields(ctx context.Context, request db.TaskRequestView, columns []db.Column, configs map[string]formFieldConfig, values map[string]string) ([]db.Column, map[string]formFieldConfig, map[string]string) {
	synthetic, sources := taskRequestFormColumns(request, columns, values)
	if len(synthetic) == 0 {
		return columns, configs, values
	}
	built := buildFormFieldConfigs(ctx, db.TaskTableName, synthetic, nil)
	source := make(map[string]db.TaskRequestInputField, len(request.InputFields))
	for _, field := range request.InputFields {
		source[strings.TrimSpace(field.Name)] = field
	}
	for _, column := range synthetic {
		field := source[sources[column.NAME]]
		cfg := built[column.NAME]
		cfg.ReadOnly = true
		cfg.Synthetic = true
		cfg.HelpText = field.HelpText
		configs[column.NAME] = cfg
		values[column.NAME] = field.Value
	}
	return append(synthetic, columns...), configs, values
}

// taskRequestFormColumns turns a task's inputs into read-only form columns.
// Values with no schema entry become plain text, in alphabetical order after
// the declared ones, so a predecessor's output is still readable.
//
// The second return maps each synthetic column's name to the input it came
// from, because a colliding input is renamed rather than dropped.
func taskRequestFormColumns(request db.TaskRequestView, existing []db.Column, current map[string]string) ([]db.Column, map[string]string) {
	if len(request.InputFields) == 0 {
		return nil, nil
	}
	taken := make(map[string]bool, len(existing))
	columnValue := make(map[string]string, len(existing))
	for _, column := range existing {
		key := strings.ToLower(strings.TrimSpace(column.NAME))
		taken[key] = true
		if current != nil {
			columnValue[key] = current[column.NAME]
		}
	}
	columns := make([]db.Column, 0, len(request.InputFields))
	sources := make(map[string]string, len(request.InputFields))
	for _, field := range request.InputFields {
		name := strings.TrimSpace(field.Name)
		if name == "" {
			continue
		}
		// A definition may declare an input named "title" or "description".
		// The record's own column wins when it already carries this input's
		// value, because two fields with one name read as a bug.
		if taken[strings.ToLower(name)] {
			if inputFoldedIntoColumn(strings.TrimSpace(field.Value), columnValue[strings.ToLower(name)]) {
				continue
			}
			// The column holds something else, so the input is renamed and
			// shown beside it: an input that silently vanishes is worse than
			// an awkward second field (#398).
			name = uniqueFieldName(name+"_request", taken)
		}
		taken[strings.ToLower(name)] = true
		label := strings.TrimSpace(field.Label)
		if label == "" {
			label = strings.TrimSpace(field.Name)
		}
		columns = append(columns, db.Column{
			NAME:        name,
			LABEL:       label,
			DATA_TYPE:   taskRequestColumnDataType(field),
			IS_NULLABLE: true,
			IS_READONLY: true,
			CHOICES:     field.Choices,
		})
		sources[name] = strings.TrimSpace(field.Name)
	}
	return columns, sources
}

// inputFoldedIntoColumn reports whether the record's column already shows this
// input's value, which makes a second field redundant.
//
// Equality alone is too strict: instanceDescription composes the ask followed
// by the definition's purpose, so a description column filled from this input
// carries more than the input does. The ask leads that composition, which is
// what the prefix check reads.
func inputFoldedIntoColumn(inputValue, columnValue string) bool {
	columnValue = strings.TrimSpace(columnValue)
	if inputValue == "" {
		// Nothing to show, and the column may well hold the definition's
		// purpose: an empty read-only field adds no information.
		return true
	}
	return columnValue == inputValue || strings.HasPrefix(columnValue, inputValue)
}

// uniqueFieldName keeps a renamed synthetic field distinct from every column
// already on the form.
func uniqueFieldName(base string, taken map[string]bool) string {
	name := base
	for i := 2; taken[strings.ToLower(name)]; i++ {
		name = base + "_" + strconv.Itoa(i)
	}
	return name
}

// taskRequestColumnDataType picks the control. It is deliberately conservative:
// anything the form has no read-only rendering for falls back to text rather
// than guessing, because a mis-rendered brief is worse than a plain one.
func taskRequestColumnDataType(field db.TaskRequestInputField) string {
	if isStructuredScopeValue(field.Value) {
		return "json"
	}
	switch db.CanonicalDataType(field.DataType) {
	case "long_text", "richtext":
		// richtext is stored as markdown; the textarea shows the source, which
		// is what a read-only brief is worth reading as.
		return "long_text"
	case "choice":
		if len(field.Choices) == 0 {
			return "text"
		}
		return "choice"
	case "boolean":
		return "bool"
	case "number":
		return "number"
	case "integer":
		return "int"
	case "decimal":
		return "decimal"
	case "date":
		return "date"
	case "datetime":
		return "datetime"
	case "email":
		return "email"
	case "url":
		return "url"
	default:
		// text, reference:*, code:* and anything unrecognised.
		return "text"
	}
}

// isStructuredScopeValue reports whether a value is a JSON object or array,
// which renderScopeValue prints indented. Those belong in a monospace pane.
func isStructuredScopeValue(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return false
	}
	switch decoded.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}
