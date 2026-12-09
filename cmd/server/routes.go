package main

import (
	"net/http"
	"velm/internal/auth"
	"velm/internal/authz"
	"velm/internal/db"
	"velm/internal/security"
)

func registerRoutes() {
	withAuth := func(permission authz.Permission, handler http.Handler) http.Handler {
		return auth.RequireAuth(
			requireFreshSession(
				security.RequestLog(
					security.Audit(
						authz.RequirePermission(
							permission,
							security.WithAppScope(
								auth.RequireCSRF(handler, store),
							),
						),
					),
				),
			),
			store,
		)
	}

	// withAuthOrAgentOnly is the issue #68 authN-surface for the two runtime
	// endpoints (/api/app-runtime/call, /api/). It authenticates either a
	// human session or an agent bearer token; both resolve to the same request
	// context, so authz is identical. CSRF and session-freshness are skipped
	// for bearer requests (the scoped token is the machine-audited
	// anti-forgery). It applies NO global authz.Permission gate or app scope —
	// matching the exact authZ behavior of the original auth.RequireAuth chain
	// these routes had. Granular per-app/per-method authorization is enforced
	// inside the handlers (handleAppRuntimeServiceCall /
	// handleAppRuntimeEndpoint).
	agentStore := db.NewAgentTokenStore()
	// withAuthOrAgentWrite is withAuthOrAgentOnly plus the write-permission
	// gate withAuth applies, so POST /api/task-instances has the same authz
	// surface as /api/save/ while still accepting agent bearer tokens.
	withAuthOrAgentWrite := func(handler http.Handler) http.Handler {
		return auth.RequireAuthWithAgents(
			requireFreshSession(
				security.RequestLog(
					security.Audit(
						authz.RequirePermission(
							authz.PermissionWrite,
							security.WithAppScope(
								auth.RequireCSRF(handler, store),
							),
						),
					),
				),
			),
			store,
			agentStore,
			agentStore,
		)
	}
	withAuthOrAgentOnly := func(handler http.Handler) http.Handler {
		return auth.RequireAuthWithAgents(
			requireFreshSession(
				security.RequestLog(
					security.Audit(
						auth.RequireCSRF(handler, store),
					),
				),
			),
			store,
			agentStore,
			agentStore,
		)
	}

	http.Handle("/", security.RequestLog(http.HandlerFunc(handleRootRoute)))
	http.Handle("/health", security.RequestLog(http.HandlerFunc(handleHealth)))
	http.Handle("/healthz", security.RequestLog(http.HandlerFunc(handleHealth)))
	http.Handle("/version", security.RequestLog(http.HandlerFunc(handleVersion)))
	http.Handle("/p/", withAuth(authz.PermissionView, http.HandlerFunc(handlePage)))
	// See newStaticAssetHandler: /static/ sets its own Cache-Control (issue #188).
	http.Handle("/static/", security.RequestLog(http.StripPrefix("/static/", newStaticAssetHandler("./web/static"))))
	// PWA: the service worker must be served from the root scope it controls.
	// `no-cache` forces the browser's update check to reach the origin instead of
	// satisfying it from a heuristic HTTP cache: a worker change must be seen on
	// the next navigation, not after a max-age expires (#348).
	http.Handle("/sw.js", security.RequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Service-Worker-Allowed", "/")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, "./web/static/sw.js")
	})))
	http.Handle("/offline.html", security.RequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		http.ServeFile(w, r, "./web/static/offline.html")
	})))
	http.Handle("/api/monitor/client", security.RequestLog(auth.RequireCSRF(http.HandlerFunc(handleClientMonitoringBeacon), store)))
	http.Handle(observabilityWebhookPath, security.RequestLog(security.Audit(http.HandlerFunc(handleObservabilityWebhook))))
	http.Handle("/api/links/", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleFormLinks), store)))
	http.Handle("/api/menu/", withAuth(authz.PermissionView, http.HandlerFunc(handleMenu)))
	http.Handle("/api/search/", withAuth(authz.PermissionView, http.HandlerFunc(handleSearch)))
	http.Handle("/api/push/config", security.RequestLog(http.HandlerFunc(handlePushConfig)))
	http.Handle("/api/push/status", withAuth(authz.PermissionView, http.HandlerFunc(handlePushStatus)))
	http.Handle("/api/push/test", withAuth(authz.PermissionView, auth.RequireCSRF(http.HandlerFunc(handlePushTest), store)))
	http.Handle("/api/push/subscribe", withAuth(authz.PermissionView, auth.RequireCSRF(http.HandlerFunc(handlePushSubscribe), store)))
	http.Handle("/api/push/unsubscribe", withAuth(authz.PermissionView, auth.RequireCSRF(http.HandlerFunc(handlePushUnsubscribe), store)))
	http.Handle("/api/notifications/panel", withAuth(authz.PermissionView, http.HandlerFunc(handleNotificationsPanel)))
	http.Handle("/api/notifications/read-all", withAuth(authz.PermissionView, http.HandlerFunc(handleMarkAllNotificationsRead)))
	http.Handle("/api/notifications/open", withAuth(authz.PermissionView, http.HandlerFunc(handleOpenNotification)))
	http.Handle("/api/export/", withAuth(authz.PermissionView, http.HandlerFunc(handleExportCSV)))
	http.Handle("/api/ai/connections", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAIConnections)))
	http.Handle("/api/ai/connections/{id}", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAIConnections)))
	http.Handle("/api/ai/connections/{id}/models/sync", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAIConnections)))
	http.Handle("/api/reference-options", withAuth(authz.PermissionView, http.HandlerFunc(handleReferenceLookup)))
	http.Handle("/api/realtime/stream", withAuth(authz.PermissionView, http.HandlerFunc(handleRealtimeStream)))
	http.Handle("/api/realtime/record-version", withAuth(authz.PermissionView, http.HandlerFunc(handleRealtimeRecordVersion)))
	http.Handle("/api/realtime/presence/heartbeat", withAuth(authz.PermissionView, http.HandlerFunc(handleRealtimePresenceHeartbeat)))
	// /docs and /d/ serve two audiences from one URL (issue #372): a signed-in
	// user gets the full catalog, a visitor with no session gets only articles
	// flagged public. OptionalAuth authenticates when a session exists and never
	// redirects; the handlers decide what a guest may see. /docs/manage stays
	// behind the normal view-permission chain — editing is session-only.
	withOptionalAuth := func(handler http.Handler) http.Handler {
		return security.RequestLog(security.Audit(auth.OptionalAuth(handler, store)))
	}
	http.Handle("/docs/manage", withAuth(authz.PermissionView, http.HandlerFunc(handleDocsManage)))
	http.Handle("/docs", withOptionalAuth(http.HandlerFunc(handleDocs)))
	http.Handle("/d/", withOptionalAuth(http.HandlerFunc(handleDocsArticle)))
	http.Handle("/knowledge", withAuth(authz.PermissionView, http.HandlerFunc(handleLegacyDocsRedirect)))
	http.Handle("/api/preferences/list-view", withAuth(authz.PermissionView, http.HandlerFunc(handleListViewPreference)))
	http.Handle("/api/preferences/theme", withAuth(authz.PermissionView, http.HandlerFunc(handleThemePreference)))
	http.Handle("/api/preferences/overlay", withAuth(authz.PermissionView, http.HandlerFunc(handleOverlayPreference)))
	http.Handle("/api/preferences/style", withAuth(authz.PermissionView, http.HandlerFunc(handleStylePreference)))
	http.Handle("/api/preferences/board-lane", withAuth(authz.PermissionView, http.HandlerFunc(handleBoardLanePreference)))
	http.Handle("/api/preferences/list-view/saved", withAuth(authz.PermissionView, http.HandlerFunc(handleListViewSavedViews)))
	http.Handle("/builder/schema", withAuth(authz.PermissionWrite, http.HandlerFunc(handleSchemaBuilderPage)))
	http.Handle("/builder/pages", withAuth(authz.PermissionWrite, http.HandlerFunc(handlePageBuilder)))
	http.Handle("/admin/app-editor", withAuth(authz.PermissionWrite, http.HandlerFunc(handlePageBuilder)))
	http.Handle("/map", withAuth(authz.PermissionView, http.HandlerFunc(handleMapRedirect)))
	// Task definition editor (slice 1). The read pages and the write actions
	// share paths, so each is registered per method: the list must stay
	// readable for a view-only user while a create or a basics save needs the
	// write permission. Method-qualified patterns are part of ServeMux's own
	// grammar (Go 1.22), and routes_matrix_test.go reads them as written.
	http.Handle("GET /task-definitions", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskDefinitionsPage)))
	http.Handle("POST /task-definitions", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionCreate), store)))
	http.Handle("GET /task-definitions/new", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskDefinitionNewPage)))
	http.Handle("GET /task-definitions/new/inputs/rows/new", withAuth(authz.PermissionView, http.HandlerFunc(handleNewDefinitionInputRowFragment)))
	http.Handle("GET /task-definitions/{slug}", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskDefinitionEditor)))
	http.Handle("POST /task-definitions/{slug}/basics", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionBasicsSave), store)))
	http.Handle("GET /task-definitions/{slug}/inputs/rows/new", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskDefinitionInputRowFragment)))
	http.Handle("POST /task-definitions/{slug}/inputs", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionInputsSave), store)))
	http.Handle("POST /task-definitions/{slug}/inputs/raw", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionRawSave), store)))
	http.Handle("POST /task-definitions/{slug}/steps", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionStepAdd), store)))
	http.Handle("POST /task-definitions/{slug}/structure", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionStructureSave), store)))
	http.Handle("POST /task-definitions/{slug}/steps/{child_slug}/remove", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionStepRemove), store)))
	http.Handle("POST /task-definitions/{slug}/steps/{child_slug}/move", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionStepMove), store)))
	http.Handle("POST /task-definitions/{slug}/steps/{child_slug}/depends", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionStepDepends), store)))
	http.Handle("POST /task-definitions/{slug}/steps/{child_slug}/mapping", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskDefinitionStepMapping), store)))
	// Task catalogue: browse, then one page per definition to order it. Reading
	// a definition's order page needs view; placing the order needs write, and
	// a state-changing POST carries the CSRF token, like every other write in
	// the app. The pre-spelling path /task-catalog is a permanent redirect for
	// bookmarks.
	http.Handle("/task-catalogue", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskCatalogPage)))
	http.Handle("GET /task-catalogue/{slug}/start", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskCatalogOrderPage)))
	http.Handle("POST /task-catalogue/{slug}/start", withAuth(authz.PermissionWrite, auth.RequireCSRF(http.HandlerFunc(handleTaskCatalogOrder), store)))
	http.Handle("/task-catalog", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskCatalogueLegacyRedirect)))
	http.Handle("/task", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskBoardPage)))
	http.Handle("/task/", withAuth(authz.PermissionView, http.HandlerFunc(handleTaskBoardPage)))
	http.Handle("/t/", withAuth(authz.PermissionView, http.HandlerFunc(handleTableView)))
	http.Handle("/f/graph/", withAuth(authz.PermissionView, http.HandlerFunc(handleFormGraph)))
	http.Handle("/f/", withAuth(
		authz.PermissionView,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handleForm(w, r)
		}),
	))
	http.Handle("/api/form/security-preview", withAuth(authz.PermissionView, http.HandlerFunc(handleFormSecurityPreview)))
	http.Handle("/api/save/", withAuth(authz.PermissionWrite, http.HandlerFunc(db.HandleSave)))
	http.Handle("/api/comments/add", withAuth(authz.PermissionWrite, http.HandlerFunc(handleAddRecordComment)))
	http.Handle("/api/bulk/update/", withAuth(authz.PermissionWrite, http.HandlerFunc(handleBulkUpdate)))
	http.Handle("/api/delete/", withAuth(authz.PermissionWrite, http.HandlerFunc(handleSoftDeleteRecord)))
	http.Handle("/api/restore/", withAuth(authz.PermissionWrite, http.HandlerFunc(handleRestoreRecord)))
	http.Handle("/api/builder/table/create", withAuth(authz.PermissionWrite, http.HandlerFunc(handleCreateBuilderTable)))
	http.Handle("/api/builder/table/update", withAuth(authz.PermissionWrite, http.HandlerFunc(handleUpdateBuilderTable)))
	http.Handle("/api/builder/table/delete", withAuth(authz.PermissionWrite, http.HandlerFunc(handleDeleteBuilderTable)))
	http.Handle("/api/builder/column/create", withAuth(authz.PermissionWrite, http.HandlerFunc(handleCreateBuilderColumn)))
	http.Handle("/api/builder/column/update", withAuth(authz.PermissionWrite, http.HandlerFunc(handleUpdateBuilderColumn)))
	http.Handle("/api/builder/column/delete", withAuth(authz.PermissionWrite, http.HandlerFunc(handleDeleteBuilderColumn)))
	http.Handle("/api/builder/schema/apply", withAuth(authz.PermissionWrite, http.HandlerFunc(handleApplyBuilderSchema)))
	http.Handle("/api/app-editor/app/create", withAuth(authz.PermissionWrite, http.HandlerFunc(handleCreateAppEditorApp)))
	http.Handle("/api/app-editor/object/save", withAuth(authz.PermissionWrite, http.HandlerFunc(handleAppEditorObjectSave)))
	http.Handle("/api/app-editor/object/delete", withAuth(authz.PermissionWrite, http.HandlerFunc(handleAppEditorObjectDelete)))
	http.Handle("/api/app-editor/publish", withAuth(authz.PermissionWrite, http.HandlerFunc(handleAppEditorPublish)))
	http.Handle("/api/pages/save", withAuth(authz.PermissionWrite, http.HandlerFunc(handleSavePageBuilder)))
	http.Handle("/api/root-route/save", withAuth(authz.PermissionWrite, http.HandlerFunc(handleSaveRootRouteTarget)))
	http.Handle("/api/docs/preview", withAuth(authz.PermissionView, http.HandlerFunc(handleDocsPreview)))
	http.Handle("/api/docs/wikilink-search", withAuth(authz.PermissionView, http.HandlerFunc(handleDocsWikilinkSearch)))
	http.Handle("/api/docs/library/save", withAuth(authz.PermissionWrite, http.HandlerFunc(handleSaveDocsLibrary)))
	http.Handle("/api/docs/library/archive", withAuth(authz.PermissionWrite, http.HandlerFunc(handleArchiveDocsLibrary)))
	http.Handle("/api/docs/article/save", withAuth(authz.PermissionWrite, http.HandlerFunc(handleSaveDocsArticle)))
	http.Handle("/api/docs/article/archive", withAuth(authz.PermissionWrite, http.HandlerFunc(handleArchiveDocsArticle)))
	http.Handle("/admin/access", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAccessControlPage)))
	// Authentication settings and identity providers (issue #388). Admin-only
	// on the same chain as the other admin pages: fresh session, audit, CSRF,
	// admin permission.
	http.Handle("/admin/authentication", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAuthenticationPage)))
	http.Handle("/admin/authentication/settings", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAuthSettingsSave)))
	http.Handle("/admin/authentication/providers", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAuthProviderSave)))
	http.Handle("/admin/authentication/providers/{slug}/toggle", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAuthProviderToggle)))
	http.Handle("/admin/authentication/providers/{slug}/delete", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAuthProviderDelete)))
	http.Handle("/admin/audit", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAuditView)))
	http.Handle("/admin/monitoring", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleMonitoringView)))
	http.Handle("/admin/scripts", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleScriptsView)))
	http.Handle("/admin/run-script", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleRunScriptPage)))
	http.Handle("/api/scripts/scope", withAuth(authz.PermissionView, http.HandlerFunc(handleScriptScope)))
	http.Handle("/api/scripts/test", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleTestScriptDryRun)))
	http.Handle("/api/scripts/run-adhoc", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleRunAdhocScript)))
	// Task instance spawn API (issue #224): authenticated write endpoint for
	// session or agent bearer callers. Lives beside /api/app-runtime/call on
	// the agent-aware chain; the write permission is enforced in the chain
	// below rather than inside the handler, matching withAuth's shape.
	http.Handle("/api/agent-tokens", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleAgentTokensCreate)))
	http.Handle("/api/task-instances", withAuthOrAgentWrite(
		http.HandlerFunc(handleTaskInstanceCreate),
	))
	// /mcp is the Model Context Protocol endpoint (issue #240). Same agent
	// token surface as the task API: bearer token or session, write permission
	// (tools mutate the task engine), CSRF skipped for bearer requests.
	http.Handle("/mcp", withAuthOrAgentWrite(
		http.HandlerFunc(handleMCP),
	))
	http.Handle("/api/app-runtime/call", withAuthOrAgentOnly(
		http.HandlerFunc(handleAppRuntimeServiceCall),
	))
	http.Handle("/api/", withAuthOrAgentOnly(
		http.HandlerFunc(handleAppRuntimeEndpoint),
	))
	http.Handle("/api/authz/roles/create", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleCreateRole)))
	http.Handle("/api/authz/permissions/create", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleCreatePermission)))
	http.Handle("/api/authz/group-memberships/grant", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleGrantGroupMembership)))
	http.Handle("/api/authz/group-memberships/revoke", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleRevokeGroupMembership)))
	http.Handle("/api/authz/role-permissions/grant", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleGrantRolePermission)))
	http.Handle("/api/authz/role-permissions/revoke", withAuth(authz.PermissionAdmin, http.HandlerFunc(handleRevokeRolePermission)))
	http.Handle("/forbidden", auth.RequireAuth(requireFreshSession(security.RequestLog(http.HandlerFunc(handleForbiddenPage))), store))
	http.Handle("/auth/login", security.RequestLog(security.Audit(http.HandlerFunc(loginPostHandler))))
	http.Handle("/auth/login/", security.RequestLog(security.Audit(http.HandlerFunc(loginPostHandler))))
	http.Handle("/logout", withAuth(authz.PermissionView, http.HandlerFunc(handleLogout)))
	http.Handle("/login", security.RequestLog(http.HandlerFunc(handleLoginPage)))
	// Federated sign-in. Both routes are public: the whole point is that the
	// visitor has no session yet. They are not audited by security.Audit
	// because there is no user to attribute a data change to; the flow writes
	// its own _security_log rows once an identity is resolved.
	http.Handle("/settings/security", withAuth(authz.PermissionView, http.HandlerFunc(handleSecuritySettingsPage)))
	http.Handle("/settings/security/unlink", withAuth(authz.PermissionView, http.HandlerFunc(handleSecurityUnlink)))
	http.Handle("/auth/oidc/{slug}/start", security.RequestLog(http.HandlerFunc(handleOIDCStart)))
	http.Handle("/auth/oidc/{slug}/callback", security.RequestLog(http.HandlerFunc(handleOIDCCallback)))
	// Passkey ceremonies (issue #391). Public like the OIDC routes, because the
	// point is to sign in without a session. CSRF is still enforced: the login
	// page issues a token, and a forged "sign me in as someone else" ceremony
	// is exactly what login CSRF is.
	http.Handle("/auth/passkey/begin", security.RequestLog(auth.RequireCSRF(http.HandlerFunc(handlePasskeyLoginBegin), store)))
	http.Handle("/auth/passkey/finish", security.RequestLog(auth.RequireCSRF(http.HandlerFunc(handlePasskeyLoginFinish), store)))
	// Passkey management lives behind the normal signed-in surface, so there is
	// one place that decides whether the caller may change their own account.
	http.Handle("/settings/security/passkeys/begin", withAuth(authz.PermissionView, http.HandlerFunc(handlePasskeyRegisterBegin)))
	http.Handle("/settings/security/passkeys/finish", withAuth(authz.PermissionView, http.HandlerFunc(handlePasskeyRegisterFinish)))
	http.Handle("/settings/security/passkeys/rename", withAuth(authz.PermissionView, http.HandlerFunc(handlePasskeyRename)))
	http.Handle("/settings/security/passkeys/delete", withAuth(authz.PermissionView, http.HandlerFunc(handlePasskeyDelete)))
	http.Handle("/login/", security.RequestLog(http.HandlerFunc(handleLoginPage)))
}
