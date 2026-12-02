package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"velm/internal/auth"
	"velm/internal/db"
)

const (
	taskBoardScopeMine       = "mine"
	taskBoardScopeGroups     = "groups"
	taskBoardUnspecifiedLane = "__unspecified__"
	taskBoardAssignedToMe    = "__me__"
	taskBoardAssignedNone    = "__unassigned__"

	// The closed lane loads a page at a time instead of being cut off at a
	// fixed number (#371). Each reveal of the lane sentinel asks for one more
	// page; the cap only exists so a crafted URL cannot ask for everything.
	taskBoardClosedPageSize = 100
	taskBoardClosedPageMax  = 5000
)

type taskBoardChoice struct {
	Value string
	Label string
}

type taskBoardGroupOption struct {
	ID    string
	Label string
}

type taskBoardUserOption struct {
	ID    string
	Label string
}

type taskBoardCard struct {
	ID              string
	AskDefinitionID string
	Href            string
	UpdateURL       string
	Number          string
	Title           string
	PriorityLabel   string
	PriorityClass   string
	GroupID         string
	GroupLabel      string
	AssignedUserID  string
	AssigneeLabel   string
	AskLabel        string
	DueAtLabel      string
	AttentionLabel  string
	AttentionClass  string
	CanDrag         bool
}

type taskBoardLane struct {
	Value   string
	Label   string
	Count   int
	CanDrop bool
	// OptIn lanes (closed) are rendered collapsed at the right edge and are
	// not drop targets: closing a task has to go through the record so a
	// closure reason is recorded (#206).
	OptIn bool
	Cards []taskBoardCard
}

type taskBoardItem struct {
	State string
	Card  taskBoardCard
	// StateGroupTotal is how many tasks in this lane exist after filtering,
	// regardless of how many rows this query returned for the lane. Only the
	// capped lane (closed) differs from len(lane.Cards).
	StateGroupTotal int
}

type taskBoardFilters struct {
	Scope      string
	GroupID    string
	Type       string
	Priority   string
	AssignedTo string
	Search     string
	// ClosedLimit caps how many closed tasks are loaded. Other lanes are
	// uncapped; the closed lane grows by one page at a time as the viewer
	// scrolls it (closed_limit query param).
	ClosedLimit int
}

type taskBoardInsight struct {
	Label string
	Count int
	Class string
}

type taskBoardMetadata struct {
	StateChoices   []taskBoardChoice
	TypeOptions    []taskBoardChoice
	PriorityLabels map[string]string
}

type taskBoardQueryContext struct {
	QueryColumns []tableQueryColumn
	QuotedColMap map[string]string
	SourceTables []string
	SourceQuery  string
}

func handleTaskBoardPage(w http.ResponseWriter, r *http.Request) {
	route := taskBoardRoute()
	if !requireAdminTableAccess(w, r, route.TableName) {
		return
	}

	table := db.GetTable(route.TableName)
	if table.ID == "" {
		http.Error(w, "Table not found", http.StatusNotFound)
		return
	}

	handleTaskBoardView(w, r, route, table)
}

func taskBoardRoute() tableRoute {
	return tableRoute{
		RouteName: "base_task",
		TableName: "base_task",
	}
}

func handleTaskBoardView(w http.ResponseWriter, r *http.Request, route tableRoute, table db.Table) {
	ctx := r.Context()
	userID := strings.TrimSpace(auth.UserIDFromRequest(r))
	queryVals := r.URL.Query()
	scope := normalizeTaskBoardScope(queryVals.Get("scope"))

	groups, err := loadTaskBoardGroups(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load task groups", http.StatusInternalServerError)
		return
	}
	selectedGroupID := normalizeTaskBoardGroup(queryVals.Get("group_id"), groups)

	queryContext, err := loadTaskBoardQueryContext(ctx, route.TableName)
	if err != nil {
		http.Error(w, "Failed to load task metadata", http.StatusInternalServerError)
		return
	}

	metadata := loadTaskBoardMetadata(table.ID)
	metadata.TypeOptions = loadTaskBoardTypeOptions(ctx, queryContext.SourceTables)
	groupMembers := map[string][]taskBoardUserOption{}
	if len(groups) > 0 {
		if loadedGroupMembers, loadErr := loadTaskBoardGroupMembers(ctx, groups); loadErr == nil {
			groupMembers = loadedGroupMembers
		}
	}

	taskType := normalizeTaskBoardType(queryVals.Get("work_type"), metadata.TypeOptions)
	priority := normalizeTaskBoardPriority(queryVals.Get("priority"), metadata.PriorityLabels)
	priorityOptions := taskBoardPriorityOptions(metadata.PriorityLabels)
	assigneeOptions := buildTaskBoardAssigneeOptions(userID, groupMembers)
	assignedTo := normalizeTaskBoardAssignedTo(queryVals.Get("assigned_to"), userID, assigneeOptions)
	serverFilter := normalizeTaskBoardSearch(queryVals.Get("q"))

	filters := taskBoardFilters{
		Scope:       scope,
		GroupID:     selectedGroupID,
		Type:        taskType,
		Priority:    priority,
		AssignedTo:  assignedTo,
		Search:      serverFilter,
		ClosedLimit: parseTaskBoardClosedLimit(queryVals.Get("closed_limit")),
	}

	items, err := loadTaskBoardItems(ctx, userID, filters, metadata.PriorityLabels, queryContext)
	if err != nil {
		log.Printf("task board: loadTaskBoardItems: %v", err)
		http.Error(w, "Failed to load task board: "+err.Error(), http.StatusInternalServerError)
		return
	}

	lanes := buildTaskBoardLanes(metadata.StateChoices, items)
	insights := buildTaskBoardInsights(items)
	canCreate := false
	appID := strings.TrimSpace(auth.AppIDFromRequest(r))
	if userID != "" && !db.IsImmutableTableName(route.TableName) {
		canCreate, err = db.UserHasPermission(ctx, userID, "write", appID)
		if err != nil {
			canCreate = false
		}
	}

	tableLabel := strings.TrimSpace(table.LABEL_PLURAL)
	if tableLabel == "" {
		tableLabel = route.TableName
	}

	viewData := newViewData(w, r, taskBoardURL(), "Task Board", "Operations")
	viewData["Uri"] = r.URL.RequestURI()
	viewData["TableName"] = route.TableName
	viewData["TableRouteName"] = route.RouteName
	viewData["TableLabel"] = tableLabel
	viewData["TableDescription"] = strings.TrimSpace(table.DESCRIPTION)
	viewData["TableCanCreate"] = canCreate
	viewData["TableCreateURL"] = newRecordURL(route)
	viewData["TaskBoard"] = true
	viewData["TaskBoardGroups"] = groups
	viewData["TaskBoardHasGroups"] = len(groups) > 0
	viewData["TaskBoardLanes"] = lanes
	viewData["TaskBoardClosedLimit"] = filters.ClosedLimit
	viewData["TaskBoardClosedNextURL"] = taskBoardClosedNextURL(r, filters.ClosedLimit)
	viewData["TaskBoardClosedLoaded"] = taskBoardLaneLoadedCount(lanes, "closed")
	viewData["TaskBoardClosedTotal"] = taskBoardLaneTotalCount(lanes, "closed")
	viewData["TaskBoardClosedHasMore"] = taskBoardLaneLoadedCount(lanes, "closed") < taskBoardLaneTotalCount(lanes, "closed")
	viewData["TaskBoardClosedLaneOpen"] = resolveBoardClosedLaneOpen(ctx, userID)
	viewData["TaskBoardListURL"] = taskBoardListURL(route)
	viewData["TaskBoardPath"] = taskBoardURL()
	viewData["TaskBoardResetURL"] = taskBoardResetURL(scope)
	viewData["TaskBoardScope"] = scope
	viewData["TaskBoardSelectedGroupID"] = selectedGroupID
	viewData["TaskBoardType"] = taskType
	viewData["TaskBoardTypeOptions"] = metadata.TypeOptions
	viewData["TaskBoardPriority"] = priority
	viewData["TaskBoardPriorityOptions"] = priorityOptions
	viewData["TaskBoardAssignedTo"] = assignedTo
	viewData["TaskBoardAssigneeOptions"] = assigneeOptions
	viewData["TaskBoardInsights"] = insights
	viewData["TaskBoardHasActiveFilters"] = taskBoardHasActiveFilters(filters)
	viewData["TaskBoardSummary"] = taskBoardSummary(scope, selectedGroupID, groups)
	viewData["TaskBoardTotalTasks"] = len(items)
	viewData["TaskBoardCanUpdate"] = canCreate
	viewData["TaskBoardUpdateURL"] = "/api/bulk/update/" + route.TableName
	viewData["TaskBoardGroupMembers"] = groupMembers
	viewData["TaskBoardSourceTables"] = queryContext.SourceTables
	viewData["ServerQuery"] = serverFilter
	viewData["QueryColumns"] = queryContext.QueryColumns

	if err := templates.ExecuteTemplate(w, "layout.html", viewData); err != nil {
		http.Error(w, "Failed to render task board", http.StatusInternalServerError)
	}
}

func normalizeTaskBoardScope(raw string) string {
	if strings.ToLower(strings.TrimSpace(raw)) == taskBoardScopeGroups {
		return taskBoardScopeGroups
	}
	return taskBoardScopeMine
}

// parseTaskBoardClosedLimit reads closed_limit and snaps it to the page grid,
// so "load 250" becomes 200 and the next request is always current+100.
func parseTaskBoardClosedLimit(raw string) int {
	limit, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || limit < taskBoardClosedPageSize {
		return taskBoardClosedPageSize
	}
	if limit > taskBoardClosedPageMax {
		return taskBoardClosedPageMax
	}
	return (limit / taskBoardClosedPageSize) * taskBoardClosedPageSize
}

// taskBoardClosedNextURL is the same board view with one more page of closed
// tasks. Filters travel with it, so paging cannot silently widen the query.
func taskBoardClosedNextURL(r *http.Request, current int) string {
	next := current + taskBoardClosedPageSize
	if next > taskBoardClosedPageMax {
		next = taskBoardClosedPageMax
	}
	query := r.URL.Query()
	query.Set("closed_limit", strconv.Itoa(next))
	if encoded := query.Encode(); encoded != "" {
		return taskBoardURL() + "?" + encoded
	}
	return taskBoardURL()
}

func normalizeTaskBoardGroup(raw string, groups []taskBoardGroupOption) string {
	groupID := strings.TrimSpace(raw)
	if groupID == "" {
		return ""
	}
	for _, group := range groups {
		if group.ID == groupID {
			return groupID
		}
	}
	return ""
}

func taskBoardListURL(route tableRoute) string {
	return "/t/" + route.RouteName
}

func taskBoardURL() string {
	return "/task"
}

// columnsPresentInAllSources reports which of cols exist on every source
// table, so the board's UNION never selects a column some descendant lacks.
func columnsPresentInAllSources(ctx context.Context, cols []string, sourceTables []string) map[string]bool {
	present := make(map[string]bool, len(cols))
	for _, col := range cols {
		present[col] = true
	}
	for _, table := range sourceTables {
		rows, err := db.Pool.Query(ctx, `
			SELECT attname FROM pg_attribute
			WHERE attrelid = to_regclass($1) AND attnum > 0 AND NOT attisdropped`, table)
		if err != nil {
			return present
		}
		have := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err == nil {
				have[name] = true
			}
		}
		rows.Close()
		for col := range present {
			if !have[col] {
				delete(present, col)
			}
		}
	}
	return present
}

func taskBoardResetURL(scope string) string {
	if normalizeTaskBoardScope(scope) == taskBoardScopeGroups {
		return taskBoardURL() + "?scope=" + taskBoardScopeGroups
	}
	return taskBoardURL()
}

func loadTaskBoardQueryContext(ctx context.Context, tableName string) (taskBoardQueryContext, error) {
	quotedTableName, err := db.QuoteIdentifier(tableName)
	if err != nil {
		return taskBoardQueryContext{}, err
	}

	schemaRows, err := db.Pool.Query(ctx, "SELECT * FROM "+quotedTableName+" LIMIT 0")
	if err != nil {
		return taskBoardQueryContext{}, err
	}
	defer schemaRows.Close()

	fieldDescriptions := schemaRows.FieldDescriptions()
	schemaCols := make([]string, len(fieldDescriptions))
	baseQuotedColMap := make(map[string]string, len(fieldDescriptions))
	filterQuotedColMap := make(map[string]string, len(fieldDescriptions))
	for i, fd := range fieldDescriptions {
		name := string(fd.Name)
		schemaCols[i] = name
		quotedCol, err := db.QuoteIdentifier(name)
		if err != nil {
			return taskBoardQueryContext{}, err
		}
		baseQuotedColMap[name] = quotedCol
		filterQuotedColMap[name] = "t." + quotedCol
	}

	sourceTables := db.ListTableQuerySources(ctx, tableName)
	if len(sourceTables) == 0 {
		sourceTables = []string{tableName}
	}
	// A descendant table created before a column was added to base_task does
	// not have it, and buildTableListSourceQuery selects every schema column
	// from every source table, so one absent column 500s the whole board
	// (the first ask-type attempt died here). Keep only columns every source
	// carries.
	common := columnsPresentInAllSources(ctx, schemaCols, sourceTables)
	kept := make([]string, 0, len(schemaCols))
	for _, col := range schemaCols {
		if common[col] {
			kept = append(kept, col)
		}
	}
	schemaCols = kept
	sourceQuery, err := buildTableListSourceQuery(schemaCols, baseQuotedColMap, sourceTables)
	if err != nil {
		return taskBoardQueryContext{}, err
	}

	cols := orderedListColumns(ctx, tableName, append([]string(nil), schemaCols...))
	return taskBoardQueryContext{
		QueryColumns: loadTableQueryColumns(tableName, cols),
		QuotedColMap: filterQuotedColMap,
		SourceTables: sourceTables,
		SourceQuery:  sourceQuery,
	}, nil
}

func loadTaskBoardGroups(ctx context.Context, userID string) ([]taskBoardGroupOption, error) {
	if userID == "" {
		return nil, nil
	}

	rows, err := db.Pool.Query(ctx, `
		SELECT
			g._id::text,
			COALESCE(NULLIF(BTRIM(g.name), ''), g._id::text) AS label
		FROM _group_membership gm
		JOIN _group g ON g._id = gm.group_id
		WHERE gm.user_id::text = $1
		ORDER BY LOWER(COALESCE(NULLIF(BTRIM(g.name), ''), g._id::text)), g._id::text
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	groups := make([]taskBoardGroupOption, 0, 8)
	for rows.Next() {
		var group taskBoardGroupOption
		if err := rows.Scan(&group.ID, &group.Label); err != nil {
			return nil, err
		}
		groups = append(groups, group)
	}
	return groups, rows.Err()
}

func loadTaskBoardGroupMembers(ctx context.Context, groups []taskBoardGroupOption) (map[string][]taskBoardUserOption, error) {
	groupMembers := make(map[string][]taskBoardUserOption, len(groups))
	if len(groups) == 0 {
		return groupMembers, nil
	}

	args := make([]any, 0, len(groups))
	placeholders := make([]string, 0, len(groups))
	seen := make(map[string]bool, len(groups))
	for _, group := range groups {
		groupID := strings.TrimSpace(group.ID)
		if groupID == "" || seen[groupID] {
			continue
		}
		seen[groupID] = true
		args = append(args, groupID)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	if len(placeholders) == 0 {
		return groupMembers, nil
	}

	query := fmt.Sprintf(`
		SELECT
			gm.group_id::text,
			u._id::text,
			COALESCE(NULLIF(BTRIM(u.name), ''), u._id::text) AS label
		FROM _group_membership gm
		JOIN _user u ON u._id::text = gm.user_id::text
		WHERE gm.group_id::text IN (%s)
		ORDER BY
			gm.group_id::text,
			LOWER(COALESCE(NULLIF(BTRIM(u.name), ''), u._id::text)),
			u._id::text
	`, strings.Join(placeholders, ", "))

	rows, err := db.Pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			groupID string
			user    taskBoardUserOption
		)
		if err := rows.Scan(&groupID, &user.ID, &user.Label); err != nil {
			return nil, err
		}
		groupMembers[groupID] = append(groupMembers[groupID], user)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return groupMembers, nil
}

func normalizeTaskBoardPriority(raw string, labels map[string]string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return ""
	}
	if taskBoardKnownPriority(value) {
		return value
	}
	if _, ok := labels[value]; ok {
		return value
	}
	return ""
}

func normalizeTaskBoardType(raw string, options []taskBoardChoice) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	for _, option := range options {
		if option.Value == value {
			return value
		}
	}
	return ""
}

func loadTaskBoardTypeOptions(ctx context.Context, sourceTables []string) []taskBoardChoice {
	options := []taskBoardChoice{{Value: "", Label: "Any Type"}}
	seen := map[string]bool{"": true}
	for _, tableName := range sourceTables {
		defaultValue := strings.TrimSpace(db.TaskTypeValueForTable(ctx, tableName))
		if defaultValue == "" || seen[defaultValue] {
			continue
		}
		seen[defaultValue] = true
		options = append(options, taskBoardChoice{Value: defaultValue, Label: defaultValue})
	}

	typeSelects := make([]string, 0, len(sourceTables))
	for _, tableName := range sourceTables {
		quotedTable, err := db.QuoteIdentifier(tableName)
		if err != nil {
			continue
		}
		typeSelects = append(typeSelects, `
			SELECT NULLIF(BTRIM(work_type), '') AS work_type
			FROM `+quotedTable+`
			WHERE _deleted_at IS NULL
			  AND NULLIF(BTRIM(work_type), '') IS NOT NULL`)
	}
	if len(typeSelects) == 0 {
		return options
	}

	rows, err := db.Pool.Query(ctx, `
		SELECT DISTINCT work_type
		FROM (`+strings.Join(typeSelects, ` UNION ALL `)+`) AS task_types
		ORDER BY 1`)
	if err != nil {
		return options
	}
	defer rows.Close()

	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			return options
		}
		item := strings.TrimSpace(value.String)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		options = append(options, taskBoardChoice{Value: item, Label: item})
	}
	return options
}

func taskBoardPriorityOptions(labels map[string]string) []taskBoardChoice {
	order := []string{"very_high", "high", "medium", "low", "very_low"}
	options := []taskBoardChoice{{Value: "", Label: "Any Priority"}}
	for _, value := range order {
		label := strings.TrimSpace(labels[value])
		if label == "" {
			label = humanizeTimelineIdentifier(value)
		}
		options = append(options, taskBoardChoice{Value: value, Label: label})
	}
	return options
}

func taskBoardKnownPriority(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "very_low", "low", "medium", "high", "very_high":
		return true
	default:
		return false
	}
}

func buildTaskBoardAssigneeOptions(userID string, groupMembers map[string][]taskBoardUserOption) []taskBoardChoice {
	options := []taskBoardChoice{{Value: "", Label: "Anyone"}}
	if strings.TrimSpace(userID) != "" {
		options = append(options, taskBoardChoice{Value: taskBoardAssignedToMe, Label: "Me"})
	}
	options = append(options, taskBoardChoice{Value: taskBoardAssignedNone, Label: "Unassigned"})

	seen := map[string]bool{
		"":                        true,
		strings.TrimSpace(userID): true,
		taskBoardAssignedToMe:     true,
		taskBoardAssignedNone:     true,
	}
	users := make([]taskBoardUserOption, 0, 16)
	for _, members := range groupMembers {
		for _, member := range members {
			memberID := strings.TrimSpace(member.ID)
			if seen[memberID] {
				continue
			}
			seen[memberID] = true
			users = append(users, taskBoardUserOption{
				ID:    memberID,
				Label: strings.TrimSpace(member.Label),
			})
		}
	}
	sort.Slice(users, func(i, j int) bool {
		leftLabel := strings.ToLower(strings.TrimSpace(users[i].Label))
		rightLabel := strings.ToLower(strings.TrimSpace(users[j].Label))
		if leftLabel != rightLabel {
			return leftLabel < rightLabel
		}
		return users[i].ID < users[j].ID
	})
	for _, user := range users {
		label := user.Label
		if label == "" {
			label = user.ID
		}
		options = append(options, taskBoardChoice{Value: user.ID, Label: label})
	}
	return options
}

func normalizeTaskBoardAssignedTo(raw, userID string, options []taskBoardChoice) string {
	value := strings.TrimSpace(raw)
	switch value {
	case "":
		return ""
	case taskBoardAssignedNone:
		return taskBoardAssignedNone
	case taskBoardAssignedToMe:
		return taskBoardAssignedToMe
	}
	// "me" is what a person types and what a hand-written link contains;
	// the sentinel is __me__. Treating the obvious spelling as an unknown
	// value silently dropped the filter and showed the whole board, which
	// reads as "you have 106 tasks" when it means "filter ignored".
	if strings.EqualFold(value, "me") {
		return taskBoardAssignedToMe
	}
	if value == strings.TrimSpace(userID) {
		return taskBoardAssignedToMe
	}
	for _, option := range options {
		if option.Value == value {
			return value
		}
	}
	return ""
}

func normalizeTaskBoardSearch(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) > 500 {
		value = value[:500]
	}
	return value
}

func taskBoardHasActiveFilters(filters taskBoardFilters) bool {
	return strings.TrimSpace(filters.GroupID) != "" ||
		strings.TrimSpace(filters.Type) != "" ||
		strings.TrimSpace(filters.Priority) != "" ||
		strings.TrimSpace(filters.AssignedTo) != "" ||
		strings.TrimSpace(filters.Search) != ""
}

func loadTaskBoardMetadata(tableID string) taskBoardMetadata {
	metadata := defaultTaskBoardMetadata()
	if strings.TrimSpace(tableID) == "" {
		return metadata
	}

	columns, err := db.GetColumns(tableID)
	if err != nil {
		return metadata
	}

	for _, column := range columns {
		switch strings.ToLower(strings.TrimSpace(column.NAME)) {
		case "state":
			if len(column.CHOICES) > 0 {
				choices := make([]taskBoardChoice, 0, len(column.CHOICES))
				for _, choice := range column.CHOICES {
					value := normalizeTaskBoardLaneValue(choice.Value)
					// Hidden states are removed ones (done, cancelled, skipped,
					// unspecified). Opt-in states (closed) still get a lane; the
					// lane itself decides that it starts collapsed.
					if taskBoardStateDisposition(value) == taskBoardStateHidden {
						continue
					}
					label := strings.TrimSpace(choice.Label)
					if label == "" {
						label = humanizeTimelineIdentifier(value)
					}
					choices = append(choices, taskBoardChoice{Value: value, Label: label})
				}
				if len(choices) > 0 {
					metadata.StateChoices = choices
				}
			}
		case "priority":
			if len(column.CHOICES) > 0 {
				labels := make(map[string]string, len(column.CHOICES))
				for _, choice := range column.CHOICES {
					value := strings.ToLower(strings.TrimSpace(choice.Value))
					if value == "" {
						continue
					}
					label := strings.TrimSpace(choice.Label)
					if label == "" {
						label = humanizeTimelineIdentifier(value)
					}
					labels[value] = label
				}
				if len(labels) > 0 {
					metadata.PriorityLabels = labels
				}
			}
		}
	}

	return metadata
}

func defaultTaskBoardMetadata() taskBoardMetadata {
	stateChoices := []taskBoardChoice{
		{Value: "pending", Label: "Pending"},
		{Value: "ready", Label: "Ready"},
		{Value: "in_progress", Label: "In Progress"},
		{Value: "closed", Label: "Closed"},
	}
	return taskBoardMetadata{
		StateChoices: stateChoices,
		PriorityLabels: map[string]string{
			"very_low":  "Very Low",
			"low":       "Low",
			"medium":    "Medium",
			"high":      "High",
			"very_high": "Very High",
		},
	}
}

func loadTaskBoardItems(ctx context.Context, userID string, filters taskBoardFilters, priorityLabels map[string]string, queryContext taskBoardQueryContext) ([]taskBoardItem, error) {
	if userID == "" {
		return nil, nil
	}
	securityEvaluators := map[string]*db.TableSecurityEvaluator{}
	securityLoaded := map[string]bool{}

	query := `
		SELECT
			t._id::text,
			COALESCE(NULLIF(BTRIM(t._record_table), ''), 'base_task') AS record_table,
			COALESCE(NULLIF(BTRIM(t.number), ''), t._id::text) AS number,
			COALESCE(NULLIF(BTRIM(t.title), ''), '(untitled task)') AS title,
			COALESCE(NULLIF(BTRIM(t.state), ''), '') AS state,
			COALESCE(NULLIF(BTRIM(t.priority), ''), '') AS priority,
			COALESCE(t.assignment_group_id::text, '') AS group_id,
			COALESCE(NULLIF(BTRIM(g.name), ''), '') AS group_label,
			COALESCE(t.assigned_user_id::text, '') AS assigned_user_id,
			COALESCE(NULLIF(BTRIM(u.name), ''), '') AS assignee_label,
			COALESCE(t.definition_id::text, '') AS definition_id,
			t.due_at,
			t._updated_at,
			(COALESCE(NULLIF(BTRIM(t.state), ''), 'pending') = 'closed') AS is_closed,
			COUNT(*) OVER (
				PARTITION BY (COALESCE(NULLIF(BTRIM(t.state), ''), 'pending') = 'closed')
			) AS state_group_total,
			ROW_NUMBER() OVER (
				PARTITION BY (COALESCE(NULLIF(BTRIM(t.state), ''), 'pending') = 'closed')
				ORDER BY t._updated_at DESC, t.number ASC
			) AS board_rn
		FROM (` + queryContext.SourceQuery + `) t
		LEFT JOIN _group g ON g._id = t.assignment_group_id
		LEFT JOIN _user u ON u._id = t.assigned_user_id
		WHERE t._deleted_at IS NULL`

	args := make([]any, 0, 6)
	switch filters.Scope {
	case taskBoardScopeGroups:
		if filters.GroupID != "" {
			query += fmt.Sprintf(" AND t.assignment_group_id::text = $%d", len(args)+1)
			args = append(args, filters.GroupID)
		} else {
			query += fmt.Sprintf(` AND EXISTS (
				SELECT 1
				FROM _group_membership gm
				WHERE gm.group_id = t.assignment_group_id
				  AND gm.user_id::text = $%d
			)`, len(args)+1)
			args = append(args, userID)
		}
	default:
		if filters.GroupID != "" {
			query += fmt.Sprintf(" AND t.assignment_group_id::text = $%d", len(args)+1)
			args = append(args, filters.GroupID)
		}
		query += fmt.Sprintf(` AND (
			t.assigned_user_id::text = $%d
			OR (
				t.assigned_user_id IS NULL
				AND EXISTS (
					SELECT 1
					FROM _group_membership gm
					WHERE gm.group_id = t.assignment_group_id
					  AND gm.user_id::text = $%d
				)
			)
		)`, len(args)+1, len(args)+1)
		args = append(args, userID)
	}

	if filters.Type != "" {
		query += fmt.Sprintf(" AND COALESCE(NULLIF(BTRIM(t.work_type), ''), '') = $%d", len(args)+1)
		args = append(args, filters.Type)
	} else {
		// Control blocks are structure, not work: an `if` or an `end` is a
		// row on the board only when asked for deliberately, so a person's
		// default list stays their tasks (Design Vision §5, AC-39/AC-40).
		query += " AND COALESCE(NULLIF(BTRIM(t.work_type), ''), 'TASK') <> 'CONTROL'"
	}

	if filters.Priority != "" {
		query += fmt.Sprintf(" AND COALESCE(NULLIF(BTRIM(t.priority), ''), '') = $%d", len(args)+1)
		args = append(args, filters.Priority)
	}

	switch filters.AssignedTo {
	case taskBoardAssignedToMe:
		query += fmt.Sprintf(" AND t.assigned_user_id::text = $%d", len(args)+1)
		args = append(args, userID)
	case taskBoardAssignedNone:
		query += " AND t.assigned_user_id IS NULL"
	case "":
	default:
		query += fmt.Sprintf(" AND t.assigned_user_id::text = $%d", len(args)+1)
		args = append(args, filters.AssignedTo)
	}

	if filters.Search != "" {
		filterClause, filterArgs, _, err := buildTableWhereClause(filters.Search, queryContext.QueryColumns, queryContext.QuotedColMap)
		if err != nil {
			filterClause = buildPlainTextWhereClause(queryContext.QueryColumns, queryContext.QuotedColMap)
			filterArgs = []any{"%" + filters.Search + "%"}
		}
		query += " AND " + filterClause
		args = append(args, filterArgs...)
	}

	query += `
		ORDER BY
			CASE t.priority
				WHEN 'very_high' THEN 1
				WHEN 'high' THEN 2
				WHEN 'medium' THEN 3
				WHEN 'low' THEN 4
				WHEN 'very_low' THEN 5
				ELSE 6
			END,
			CASE WHEN t.due_at IS NULL THEN 1 ELSE 0 END,
			t.due_at ASC,
			t._updated_at DESC,
			t.number ASC`

	// The closed lane is not capped at a fixed number any more: it loads one
	// page (taskBoardClosedPageSize) and grows by a page each time the viewer
	// scrolls to the bottom of the lane. state_group_total carries the real
	// lane count so the header badge still shows the total, not the page.
	args = append(args, filters.ClosedLimit)
	query = `
		WITH board AS (
		` + query + `
		)
		SELECT
			_id, record_table, number, title, state, priority, group_id,
			group_label, assigned_user_id, assignee_label, definition_id,
			due_at, _updated_at, state_group_total
		FROM board
		WHERE NOT is_closed OR board_rn <= $` + strconv.Itoa(len(args)) + `
		ORDER BY
			CASE priority
				WHEN 'very_high' THEN 1
				WHEN 'high' THEN 2
				WHEN 'medium' THEN 3
				WHEN 'low' THEN 4
				WHEN 'very_low' THEN 5
				ELSE 6
			END,
			CASE WHEN due_at IS NULL THEN 1 ELSE 0 END,
			due_at ASC,
			_updated_at DESC,
			number ASC`

	rows, err := db.Pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]taskBoardItem, 0, 24)
	now := time.Now()
	for rows.Next() {
		var (
			id              string
			recordTable     string
			number          string
			title           string
			state           string
			priority        string
			groupID         string
			groupLabel      string
			assignedUserID  string
			assigneeLabel   string
			definitionID    string
			dueAt           sql.NullTime
			updatedAt       sql.NullTime
			stateGroupTotal int
		)
		if err := rows.Scan(&id, &recordTable, &number, &title, &state, &priority, &groupID, &groupLabel, &assignedUserID, &assigneeLabel, &definitionID, &dueAt, &updatedAt, &stateGroupTotal); err != nil {
			return nil, err
		}
		recordTable = strings.TrimSpace(recordTable)
		if recordTable == "" {
			recordTable = "base_task"
		}
		if !securityLoaded[recordTable] {
			evaluator, err := db.LoadTableSecurityEvaluator(ctx, recordTable, userID)
			if err != nil {
				return nil, err
			}
			securityEvaluators[recordTable] = evaluator
			securityLoaded[recordTable] = true
		}
		rawRecord := map[string]any{
			"_id":                 id,
			"_record_table":       recordTable,
			"number":              strings.TrimSpace(number),
			"title":               strings.TrimSpace(title),
			"state":               strings.TrimSpace(state),
			"priority":            strings.TrimSpace(priority),
			"assignment_group_id": strings.TrimSpace(groupID),
			"assigned_user_id":    strings.TrimSpace(assignedUserID),
			"definition_id":       strings.TrimSpace(definitionID),
			"due_at":              dueAt.Time,
			"_updated_at":         updatedAt.Time,
		}
		filteredRecord, readable := db.FilterReadableRecord(securityEvaluators[recordTable], rawRecord)
		if !readable {
			continue
		}
		filteredState, stateVisible := filteredRecord["state"]
		if !stateVisible || filteredState == nil {
			continue
		}
		numberValue := strings.TrimSpace(fmt.Sprint(filteredRecord["number"]))
		titleValue := strings.TrimSpace(fmt.Sprint(filteredRecord["title"]))
		priorityValue := strings.TrimSpace(fmt.Sprint(filteredRecord["priority"]))
		groupIDValue := strings.TrimSpace(fmt.Sprint(filteredRecord["assignment_group_id"]))
		assignedUserIDValue := strings.TrimSpace(fmt.Sprint(filteredRecord["assigned_user_id"]))
		stateValue := strings.TrimSpace(fmt.Sprint(filteredState))
		groupLabelValue := strings.TrimSpace(groupLabel)
		if filteredRecord["assignment_group_id"] == nil {
			groupLabelValue = ""
		}
		assigneeLabelValue := strings.TrimSpace(assigneeLabel)
		if filteredRecord["assigned_user_id"] == nil {
			assigneeLabelValue = ""
		}

		card := taskBoardCard{
			ID:              id,
			AskDefinitionID: strings.TrimSpace(definitionID),
			Href:            buildRecordFormURL(recordTable, id),
			UpdateURL:       taskBoardBulkUpdateURL(recordTable),
			Number:          numberValue,
			Title:           titleValue,
			PriorityLabel:   taskBoardPriorityLabel(priorityValue, priorityLabels),
			PriorityClass:   taskBoardPriorityClass(priorityValue),
			GroupID:         groupIDValue,
			GroupLabel:      groupLabelValue,
			AssignedUserID:  assignedUserIDValue,
			AssigneeLabel:   assigneeLabelValue,
			DueAtLabel:      formatTaskBoardTimestamp(dueAt, updatedAt),
			AttentionLabel:  taskBoardAttentionLabel(now, dueAt, updatedAt),
			AttentionClass:  taskBoardAttentionClass(now, dueAt, updatedAt),
			CanDrag:         assignedUserIDValue != "",
		}
		if card.Number == "" {
			card.Number = id
		}
		if card.Title == "" {
			card.Title = "(untitled task)"
		}

		items = append(items, taskBoardItem{
			State:           normalizeTaskBoardLaneValue(stateValue),
			Card:            card,
			StateGroupTotal: stateGroupTotal,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	applyTaskBoardAskLabels(ctx, items)
	return items, nil
}

// applyTaskBoardAskLabels fills each card's AskLabel with what the task is
// asking of its doer (#225), from base_task.ask, falling back to the
// definition's ask and then to the definition's name. Batched, and not a
// JOIN on the board source query: the source is a UNION ALL over a table and
// its descendants, and joining against an inherited column set broke the
// board query (ask-type work).
func applyTaskBoardAskLabels(ctx context.Context, items []taskBoardItem) {
	cardIDs := make([]string, 0, len(items))
	defIDs := make([]string, 0, len(items))
	seenCards := map[string]bool{}
	seenDefs := map[string]bool{}
	for _, item := range items {
		if id := strings.TrimSpace(item.Card.ID); id != "" && !seenCards[id] {
			seenCards[id] = true
			cardIDs = append(cardIDs, id)
		}
		if defID := item.Card.AskDefinitionID; defID != "" && !seenDefs[defID] {
			seenDefs[defID] = true
			defIDs = append(defIDs, defID)
		}
	}

	taskAsks := map[string]string{}
	if len(cardIDs) > 0 {
		rows, err := db.Pool.Query(ctx,
			`SELECT _id::text, COALESCE(ask, '') FROM base_task WHERE _id::text = ANY($1)`, cardIDs)
		if err == nil {
			for rows.Next() {
				var cardID, ask string
				if err := rows.Scan(&cardID, &ask); err == nil {
					taskAsks[cardID] = ask
				}
			}
			rows.Close()
		}
	}

	type definitionAsk struct {
		ask  string
		name string
	}
	defs := map[string]definitionAsk{}
	if len(defIDs) > 0 {
		rows, err := db.Pool.Query(ctx,
			`SELECT _id::text, COALESCE(ask, ''), COALESCE(NULLIF(BTRIM(display_name), ''), slug)
			 FROM base_task_definition
			 WHERE _id::text = ANY($1) AND _deleted_at IS NULL`, defIDs)
		if err == nil {
			for rows.Next() {
				var defID string
				var d definitionAsk
				if err := rows.Scan(&defID, &d.ask, &d.name); err == nil {
					defs[defID] = d
				}
			}
			rows.Close()
		}
	}

	for i := range items {
		d := defs[items[i].Card.AskDefinitionID]
		items[i].Card.AskLabel = taskBoardAskLabel(taskAsks[items[i].Card.ID], d.ask, d.name)
	}
}

// taskBoardAskLabel picks the badge text. The task's own ask wins; the
// definition's ask covers rows created before the column existed; the
// definition name is the last resort so a definition-spawned card is never
// unlabelled. A flat task with no ask at all has no badge.
func taskBoardAskLabel(taskAsk, definitionAsk, definitionName string) string {
	if label := db.TaskAskLabel(taskAsk); label != "" {
		return label
	}
	if label := db.TaskAskLabel(definitionAsk); label != "" {
		return label
	}
	return strings.TrimSpace(definitionName)
}

// laneHasChoice reports whether stateChoices already carries value.
func laneHasChoice(stateChoices []taskBoardChoice, value string) bool {
	value = normalizeTaskBoardLaneValue(value)
	for _, choice := range stateChoices {
		if normalizeTaskBoardLaneValue(choice.Value) == value {
			return true
		}
	}
	return false
}

// BTRIMEQ compares two strings the way the board SQL BTRIMs titles.
func taskBoardBulkUpdateURL(tableName string) string {
	tableName = strings.TrimSpace(strings.ToLower(tableName))
	if tableName == "" {
		tableName = "base_task"
	}
	return "/api/bulk/update/" + tableName
}

func buildTaskBoardLanes(stateChoices []taskBoardChoice, items []taskBoardItem) []taskBoardLane {
	lanes := make([]taskBoardLane, 0, allocHintSum(len(stateChoices), 5))
	laneIndex := make(map[string]int, allocHintSum(len(stateChoices), 5))

	// Canonical states always get lanes, even when empty: a workflow
	// board must show where work lands next and where it ends, not only
	// lanes that happen to have cards. Column choices merge in after, so
	// table-specific states keep their labels.
	canonicalStates := []string{"pending", "ready", "in_progress", "closed"}
	for _, state := range canonicalStates {
		if laneHasChoice(stateChoices, state) {
			continue
		}
		stateChoices = append(stateChoices, taskBoardChoice{Value: state, Label: ""})
	}
	sort.SliceStable(stateChoices, func(i, j int) bool {
		leftRank := taskBoardStateSortRank(stateChoices[i].Value)
		rightRank := taskBoardStateSortRank(stateChoices[j].Value)
		if leftRank != rightRank {
			return leftRank < rightRank
		}
		return false
	})

	for _, choice := range stateChoices {
		value := normalizeTaskBoardLaneValue(choice.Value)
		if _, exists := laneIndex[value]; exists {
			continue
		}
		label := strings.TrimSpace(choice.Label)
		if label == "" {
			label = taskBoardLaneLabel(value)
		}
		laneIndex[value] = len(lanes)
		lanes = append(lanes, taskBoardLane{
			Value:   value,
			Label:   label,
			CanDrop: taskBoardStateDisposition(value) == taskBoardStateShown,
			OptIn:   taskBoardStateDisposition(value) == taskBoardStateOptIn,
		})
	}

	unknownStates := make([]string, 0, 4)
	seenUnknown := map[string]bool{}
	for _, item := range items {
		if _, exists := laneIndex[item.State]; exists || seenUnknown[item.State] {
			continue
		}
		seenUnknown[item.State] = true
		unknownStates = append(unknownStates, item.State)
	}
	sort.Slice(unknownStates, func(i, j int) bool {
		leftRank := taskBoardStateSortRank(unknownStates[i])
		rightRank := taskBoardStateSortRank(unknownStates[j])
		if leftRank != rightRank {
			return leftRank < rightRank
		}
		return taskBoardLaneLabel(unknownStates[i]) < taskBoardLaneLabel(unknownStates[j])
	})
	for _, state := range unknownStates {
		laneIndex[state] = len(lanes)
		lanes = append(lanes, taskBoardLane{
			Value:   state,
			Label:   taskBoardLaneLabel(state),
			CanDrop: false,
		})
	}

	for _, item := range items {
		index, ok := laneIndex[item.State]
		if !ok {
			continue
		}
		lanes[index].Cards = append(lanes[index].Cards, item.Card)
		if item.StateGroupTotal > lanes[index].Count {
			lanes[index].Count = item.StateGroupTotal
		}
	}
	for index := range lanes {
		if len(lanes[index].Cards) > lanes[index].Count {
			lanes[index].Count = len(lanes[index].Cards)
		}
	}

	return lanes
}

// taskBoardLaneLoadedCount and taskBoardLaneTotalCount let the template decide
// whether a capped lane still has rows behind it: loaded < total means the
// scroll sentinel should be rendered.
func taskBoardLaneLoadedCount(lanes []taskBoardLane, value string) int {
	for _, lane := range lanes {
		if lane.Value == value {
			return len(lane.Cards)
		}
	}
	return 0
}

func taskBoardLaneTotalCount(lanes []taskBoardLane, value string) int {
	for _, lane := range lanes {
		if lane.Value == value {
			return lane.Count
		}
	}
	return 0
}

func buildTaskBoardInsights(items []taskBoardItem) []taskBoardInsight {
	overdueCount := 0
	staleCount := 0
	for _, item := range items {
		switch strings.TrimSpace(item.Card.AttentionLabel) {
		case "Overdue":
			overdueCount++
		default:
			if strings.HasPrefix(item.Card.AttentionLabel, "Stale ") {
				staleCount++
			}
		}
	}

	insights := make([]taskBoardInsight, 0, 3)
	if overdueCount > 0 {
		insights = append(insights, taskBoardInsight{Label: "Overdue", Count: overdueCount, Class: "ui-badge-danger"})
	}
	if staleCount > 0 {
		insights = append(insights, taskBoardInsight{Label: "Stale", Count: staleCount, Class: "ui-badge-warn"})
	}
	return insights
}

func taskBoardPriorityLabel(priority string, labels map[string]string) string {
	value := strings.ToLower(strings.TrimSpace(priority))
	if value == "" {
		return ""
	}
	if label := strings.TrimSpace(labels[value]); label != "" {
		return label
	}
	return humanizeTimelineIdentifier(value)
}

func taskBoardPriorityClass(priority string) string {
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case "very_high", "high":
		return "ui-badge-danger"
	case "medium":
		return "ui-badge-warn"
	default:
		return "ui-badge-neutral"
	}
}

func formatTaskBoardTimestamp(dueAt, updatedAt sql.NullTime) string {
	if dueAt.Valid {
		return "Due " + dueAt.Time.Local().Format("2006-01-02")
	}
	if updatedAt.Valid {
		return "Updated " + updatedAt.Time.Local().Format("2006-01-02")
	}
	return ""
}

func taskBoardAttentionLabel(now time.Time, dueAt, updatedAt sql.NullTime) string {
	label, _ := taskBoardAttention(now, dueAt, updatedAt)
	return label
}

func taskBoardAttentionClass(now time.Time, dueAt, updatedAt sql.NullTime) string {
	_, className := taskBoardAttention(now, dueAt, updatedAt)
	return className
}

func taskBoardAttention(now time.Time, dueAt, updatedAt sql.NullTime) (string, string) {
	if dueAt.Valid {
		if dueAt.Time.Before(now) {
			return "Overdue", "ui-badge-danger"
		}
		if dueAt.Time.Before(now.Add(48 * time.Hour)) {
			return "Due Soon", "ui-badge-warn"
		}
	}
	if updatedAt.Valid {
		staleDays := int(now.Sub(updatedAt.Time).Hours() / 24)
		if staleDays >= 7 {
			return fmt.Sprintf("Stale %dd", staleDays), "ui-badge-neutral"
		}
	}
	return "", ""
}

func taskBoardSummary(scope, groupID string, groups []taskBoardGroupOption) string {
	if scope == taskBoardScopeGroups {
		if label := taskBoardGroupLabel(groupID, groups); label != "" {
			return "Tasks for " + label
		}
		return "Tasks for all of my groups"
	}
	if label := taskBoardGroupLabel(groupID, groups); label != "" {
		return "Tasks assigned to me plus unassigned work for " + label
	}
	return "Tasks assigned to me plus unassigned work from my groups"
}

func taskBoardGroupLabel(groupID string, groups []taskBoardGroupOption) string {
	for _, group := range groups {
		if group.ID == groupID {
			return group.Label
		}
	}
	return ""
}

func normalizeTaskBoardLaneValue(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return taskBoardUnspecifiedLane
	}
	return normalized
}

func taskBoardLaneLabel(value string) string {
	if value == taskBoardUnspecifiedLane {
		return "Unspecified"
	}
	return humanizeTimelineIdentifier(value)
}

// taskBoardDisposition says how a state relates to the board. A boolean cannot
// express the three cases: states that are gone and must never appear, states
// that are lanes, and states that deserve a lane only when asked for.
type taskBoardDisposition int

const (
	taskBoardStateHidden taskBoardDisposition = iota
	taskBoardStateShown
	taskBoardStateOptIn
)

func taskBoardStateDisposition(value string) taskBoardDisposition {
	switch normalizeTaskBoardLaneValue(value) {
	case taskBoardUnspecifiedLane, "done", "cancelled", "skipped":
		// Removed states and rows with no state at all: no lane, ever.
		return taskBoardStateHidden
	case "new", "ready_to_close":
		// Pre-#206 state names. Migration 085 rewrote every row, so these
		// should not exist; if one survives somewhere it must not earn a
		// lane that looks like part of the workflow.
		return taskBoardStateHidden
	case "closed":
		// Closed is a real state, but an opt-in lane: work that closed this
		// morning should stay visible without a durable column of everything
		// that ever finished.
		return taskBoardStateOptIn
	default:
		return taskBoardStateShown
	}
}

func taskBoardStateSortRank(value string) int {
	switch normalizeTaskBoardLaneValue(value) {
	case "pending":
		return 10
	case "ready":
		return 20
	case "in_progress":
		return 30
	case "blocked":
		return 40
	case "closed", "done", "cancelled":
		return 50
	case taskBoardUnspecifiedLane:
		return 60
	default:
		return 70
	}
}
