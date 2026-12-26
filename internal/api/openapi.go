package api

import (
	"net/http"
	"strings"
)

// openAPISpec returns the OpenAPI 3.1 description of every route served by
// Routes. It is built in Go (rather than committed as a static file) so the
// route-coverage test in openapi_test.go can compare it against the live mux
// and fail if the two drift.
func openAPISpec() map[string]any {
	paths := openAPIPaths()
	// Every /api/ route requires one of the two credentials (authentication is
	// on by default). The spec records both so a generated client can offer them.
	for path, item := range paths {
		if !strings.HasPrefix(path, "/api/") {
			continue
		}
		pathItem, ok := item.(map[string]any)
		if !ok {
			continue
		}
		op, ok := pathItem["get"].(map[string]any)
		if !ok {
			continue
		}
		op["security"] = []map[string]any{
			{"bearerAuth": []string{}},
			{"apiKeyAuth": []string{}},
		}
		if responses, ok := op["responses"].(map[string]any); ok {
			responses["401"] = problemResponse()
		}
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "Tuitio Backend API",
			"version": "1.0.0",
			"description": "Indexer and REST API for Tuitio, a milestone-gated tuition escrow on Stellar (testnet). " +
				"API versions are selected by URL prefix: /api/v1 (current) and /api/v2 (next breaking-change line). " +
				"The unversioned /api/* prefix is a deprecated alias of /api/v1. " +
				"Deprecation policy: breaking changes ship only under a new version prefix, and a deprecated " +
				"version stays available, unchanged, for a minimum 90-day overlap before removal.",
		},
		"x-deprecation-policy": map[string]any{
			"minimum_overlap_days": 90,
			"summary":              "Breaking changes ship under a new URL prefix (/api/vN). The previous version continues to work unchanged for at least 90 days after the replacement version is published, then is removed.",
			"deprecated_versions": []map[string]any{
				{
					"prefix":      "/api",
					"replaced_by": "/api/v1",
					"note":        "Unversioned /api/* routes are an alias of /api/v1 and are deprecated.",
				},
			},
			"signaling": "Responses on deprecated routes carry a Deprecation header and a Link header with rel=\"successor-version\" pointing at the replacement URL.",
		},
		"servers": []map[string]any{
			{"url": "/", "description": "This service"},
		},
		"paths": paths,
		"components": map[string]any{
			"schemas": openAPISchemas(),
			"securitySchemes": map[string]any{
				"adminToken": map[string]any{"type": "http", "scheme": "bearer"},
				"bearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "JWT",
					"description":  "RS256 JWT verified against the configured JWKS endpoint.",
				},
				"apiKeyAuth": map[string]any{
					"type":        "apiKey",
					"in":          "header",
					"name":        "X-API-Key",
					"description": "API key looked up in the api_keys table.",
				},
			},
		},
	}
}

func openAPIPaths() map[string]any {
	paths := map[string]any{
		"/": map[string]any{
			"get": map[string]any{
				"summary":     "Service descriptor",
				"operationId": "getRoot",
				"responses":   map[string]any{"200": responseRef("ServiceDescriptor")},
			},
		},
		"/healthz": map[string]any{
			"get": map[string]any{
				"summary":     "Liveness probe (process up; checks no dependencies)",
				"operationId": "getHealthz",
				"responses":   map[string]any{"200": responseRef("Status")},
			},
		},
		"/healthz/rpc": map[string]any{
			"get": map[string]any{
				"summary":     "RPC-reachability probe, distinct from the database check in /healthz",
				"operationId": "getHealthzRpc",
				"responses": map[string]any{
					"200": responseRef("Status"),
					"503": responseRef("Status"),
				},
			},
		},
		"/readyz": map[string]any{
			"get": map[string]any{
				"summary":     "Readiness probe (database reachable, indexer fresh and near the chain tip)",
				"operationId": "getReadyz",
				"responses": map[string]any{
					"200": responseRef("Readiness"),
					"503": responseRef("Readiness"),
				},
			},
		},
		"/api/admin/reconcile": map[string]any{
			"post": map[string]any{
				"summary":     "Start a reconciliation pass (admin, audited)",
				"operationId": "adminReconcile",
				"security":    adminSecurity(),
				"responses": map[string]any{
					"202": responseRef("Status"),
					"401": errorResponse(),
					"413": errorResponse(),
					"503": errorResponse(),
				},
			},
		},
		"/api/admin/audit": map[string]any{
			"get": map[string]any{
				"summary":     "Append-only trail of admin actions, newest first (admin, audited)",
				"operationId": "listAdminAudit",
				"security":    adminSecurity(),
				"parameters": []map[string]any{
					queryParam("limit", "Maximum number of entries to return (default 50)"),
					queryParam("cursor", "Opaque cursor from the previous page's next_cursor"),
				},
				"responses": map[string]any{
					"200": responseRef("AdminAuditPage"),
					"400": errorResponse(),
					"401": errorResponse(),
					"503": errorResponse(),
				},
			},
		},
		"/api/admin/reload": map[string]any{
			"post": map[string]any{
				"summary":     "Reload runtime configuration without restarting (admin, audited)",
				"operationId": "adminReload",
				"security":    adminSecurity(),
				"responses": map[string]any{
					"200": responseRef("Status"),
					"401": errorResponse(),
					"500": errorResponse(),
					"503": errorResponse(),
				},
			},
		},
		"/openapi.json": map[string]any{
			"get": map[string]any{
				"summary":     "This OpenAPI 3.1 document",
				"operationId": "getOpenAPI",
				"responses": map[string]any{
					"200": map[string]any{
						"description": "OpenAPI 3.1 document",
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{"type": "object"},
							},
						},
					},
				},
			},
		},
		"/admin/reload": map[string]any{
			"post": map[string]any{
				"summary":     "Reload runtime configuration",
				"operationId": "reloadConfig",
				"responses": map[string]any{
					"200": responseRef("Status"),
					"503": errorResponse(),
				},
			},
		},
	}
	// The unversioned /api/* routes are a deprecated alias of /api/v1; the
	// versioned prefixes are the supported surface. Operation ids carry a
	// version suffix so they stay unique across the document.
	merge := func(items map[string]any) {
		for p, item := range items {
			paths[p] = item
		}
	}
	merge(apiPathItems("/api", "", true))
	merge(apiPathItems("/api/"+apiVersionV1, "V1", false))
	merge(apiPathItems("/api/"+apiVersionV2, "V2", false))
	return paths
}

// apiPathItems returns the OpenAPI path items for one API prefix (/api,
// /api/v1 or /api/v2). opSuffix keeps operationIds unique across versions.
func apiPathItems(prefix, opSuffix string, deprecated bool) map[string]any {
	op := func(id, summary string, params []map[string]any, responses map[string]any) map[string]any {
		m := map[string]any{
			"summary":     summary,
			"operationId": id + opSuffix,
			"responses":   responses,
		}
		if params != nil {
			m["parameters"] = params
		}
		if deprecated {
			m["deprecated"] = true
		}
		return m
	}
	streamOK := map[string]any{
		"description": "A text/event-stream of activity events",
		"content": map[string]any{
			"text/event-stream": map[string]any{
				"schema": map[string]any{"type": "string"},
			},
		},
	}
	paths := map[string]any{
		prefix + "/institutions": map[string]any{
			"get": op("listInstitutions", "List all registered institutions", paginationParams(),
				map[string]any{"200": responseRef("InstitutionPage"), "400": errorResponse()}),
		},
		prefix + "/institutions/{address}": map[string]any{
			"get": op("getInstitution", "Get a single institution by Stellar address",
				[]map[string]any{pathParam("address", "Stellar account address of the institution")},
				map[string]any{
					"200": responseRef("Institution"),
					"404": errorResponse(),
				}),
		},
		prefix + "/institutions/{address}/stats": map[string]any{
			"get": op("getInstitutionStats", "Per-institution grant and term totals aggregated in SQL",
				[]map[string]any{pathParam("address", "Stellar account address of the institution")},
				map[string]any{
					"200": responseRef("InstitutionStats"),
					"404": errorResponse(),
				}),
		},
		prefix + "/institutions/{address}/grants": map[string]any{
			"get": op("listInstitutionGrants", "List the grants of one institution",
				[]map[string]any{
					pathParam("address", "Stellar account address of the institution"),
					queryParam("status", "Filter by grant status (e.g. active)"),
					queryParam("limit", "Maximum number of grants to return (default 50)"),
					queryParam("cursor", "Opaque cursor from a previous page"),
				},
				map[string]any{
					"200": responseRef("GrantPage"),
					"404": errorResponse(),
				}),
		},
		prefix + "/institutions/{address}/reviews": map[string]any{
			"get": op("listInstitutionReviews", "List reviews and cached rating for an institution",
				[]map[string]any{pathParam("address", "Stellar account address of the institution")},
				map[string]any{
					"200": map[string]any{"description": "Institution reviews and cached rating"},
					"404": errorResponse(),
				}),
			"post": op("submitInstitutionReview", "Submit a sponsor review for an institution",
				[]map[string]any{pathParam("address", "Stellar account address of the institution")},
				map[string]any{
					"201": map[string]any{"description": "Review created"},
					"400": errorResponse(),
					"403": errorResponse(),
					"409": errorResponse(),
				}),
		},
		prefix + "/reviews": map[string]any{
			"post": op("submitReview", "Submit an institution review",
				nil,
				map[string]any{
					"201": map[string]any{"description": "Review created"},
					"400": errorResponse(),
					"403": errorResponse(),
					"409": errorResponse(),
				}),
		},
		prefix + "/grants": map[string]any{
			"get": op("listGrants", "List grants, optionally filtered",
				[]map[string]any{
					queryParam("sponsor", "Filter by sponsor Stellar address"),
					queryParam("institution", "Filter by institution Stellar address"),
					queryParam("status", "Filter by grant status (e.g. active)"),
					pageLimitParam(),
					queryParam("cursor", "Opaque cursor returned as next_cursor on the previous page"),
				},
				map[string]any{"200": responseRef("GrantPage"), "400": errorResponse()}),
		},
		prefix + "/grants/due": map[string]any{
			"get": op("listDueTerms", "Settlement queue: terms releasable now",
				[]map[string]any{
					queryParam("as_of", "Unix timestamp to evaluate against (default: now)"),
					queryParam("limit", "Maximum number of entries to return (default 50)"),
					queryParam("fields", "Comma-separated subset of fields to return on each item"),
				},
				map[string]any{
					"200": responseRef("DueTerms"),
					"400": errorResponse(),
				}),
		},
		prefix + "/grants/{id}": map[string]any{
			"get": op("getGrant", "Get a single grant by id",
				[]map[string]any{pathParam("id", "Numeric grant id")},
				map[string]any{
					"200": responseRef("Grant"),
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/grants/{id}/terms": map[string]any{
			"get": op("listTerms", "List the milestone terms of a grant",
				[]map[string]any{pathParam("id", "Numeric grant id")},
				map[string]any{
					"200": responseRef("Terms"),
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/grants/{id}/terms/{index}": map[string]any{
			"get": op("getTerm", "Get one milestone term with release eligibility",
				[]map[string]any{
					pathParam("id", "Numeric grant id"),
					pathParam("index", "Zero-based term index"),
				},
				map[string]any{
					"200": responseRef("TermDetail"),
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/grants/{id}/lifecycle": map[string]any{
			"get": op("getGrantLifecycle", "Grant and term state transitions in chain order",
				[]map[string]any{pathParam("id", "Numeric grant id")},
				map[string]any{
					"200": responseRef("GrantLifecycle"),
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/admin/grants/import": map[string]any{
			"post": op("importGrants", "Validate and import grants against escrow contract state", nil,
				map[string]any{
					"200": responseRef("GrantImportResponse"),
					"400": errorResponse(),
					"500": errorResponse(),
					"503": errorResponse(),
				}),
		},
		prefix + "/grants/{id}/activity": map[string]any{
			"get": op("listGrantActivity", "Audit events scoped to one grant",
				[]map[string]any{
					pathParam("id", "Numeric grant id"),
					pageLimitParam(),
					queryParam("cursor", "Opaque cursor returned as next_cursor on the previous page"),
				},
				map[string]any{
					"200": responseRef("ActivityPage"),
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/search": map[string]any{
			"get": op("searchAddresses", "Address-prefix search over institutions and grant parties",
				[]map[string]any{
					queryParam("q", "Address prefix to search for"),
					queryParam("limit", "Maximum number of results to return (default 50)"),
				},
				map[string]any{
					"200": responseRef("SearchResults"),
					"400": errorResponse(),
				}),
		},
		prefix + "/activity": map[string]any{
			"get": op("listActivity", "Recent indexed activity", paginationParams(),
				map[string]any{"200": responseRef("ActivityPage"), "400": errorResponse()}),
		},
		prefix + "/activity/stream": map[string]any{
			"get": op("streamActivity", "Server-Sent Events stream of live indexed activity", nil,
				map[string]any{
					"200": streamOK,
					"503": errorResponse(),
				}),
		},
		prefix + "/subscriptions": map[string]any{
			"get": op("listSubscriptions", "List the subscriptions registered for an address",
				[]map[string]any{queryParam("address", "Subscriber Stellar address")},
				map[string]any{
					"200": responseRef("SubscriptionList"),
					"400": errorResponse(),
				}),
			"post": op("createSubscription", "Register a subscription to grant or institution updates",
				nil,
				map[string]any{
					"200": responseRef("Subscription"),
					"201": responseRef("Subscription"),
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/subscriptions/stream": map[string]any{
			"get": op("streamSubscriptions", "Server-Sent Events stream of a subscriber's notifications",
				[]map[string]any{queryParam("address", "Subscriber Stellar address")},
				map[string]any{
					"200": streamOK,
					"400": errorResponse(),
				}),
		},
		prefix + "/subscriptions/{id}": map[string]any{
			"delete": op("deleteSubscription", "Remove a subscription by id",
				[]map[string]any{pathParam("id", "Numeric subscription id")},
				map[string]any{
					"204": map[string]any{"description": "Subscription removed"},
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
		prefix + "/stats": map[string]any{
			"get": op("getStats", "Aggregate counts across the read model", nil,
				map[string]any{"200": responseRef("Stats")}),
		},
		prefix + "/stats/timeseries": map[string]any{
			"get": op("getStatsTimeseries", "Per-day released/disputed/refunded term counts over a window",
				[]map[string]any{integerQueryParam("days", "Number of days to include (1-365, default 30)", map[string]any{
					"type": "integer", "default": 30, "minimum": 1, "maximum": 365,
				})},
				map[string]any{
					"200": responseRef("StatsTimeseries"),
					"400": errorResponse(),
				}),
		},
		prefix + "/indexer": map[string]any{
			"get": op("getIndexerStatus", "Indexer progress and skipped-history report", nil,
				map[string]any{"200": responseRef("IndexerStatus")}),
		},
		prefix + "/webhooks": map[string]any{
			"get": op("listWebhooks", "List registered webhook subscriptions (secrets omitted)", nil,
				map[string]any{"200": responseRef("WebhookSubscriptionList")}),
			"post": op("createWebhook", "Register a webhook callback URL for grant state changes", nil,
				map[string]any{
					"201": responseRef("WebhookSubscription"),
					"400": errorResponse(),
				}),
		},
		prefix + "/webhooks/{id}": map[string]any{
			"delete": op("deleteWebhook", "Unregister a webhook subscription",
				[]map[string]any{pathParam("id", "Numeric subscription id")},
				map[string]any{
					"204": map[string]any{"description": "Deleted"},
					"404": errorResponse(),
				}),
		},
		prefix + "/webhooks/{id}/deliveries": map[string]any{
			"get": op("listWebhookDeliveries", "Webhook delivery log for one subscription",
				[]map[string]any{
					pathParam("id", "Numeric subscription id"),
					queryParam("limit", "Maximum number of deliveries to return (default 50)"),
				},
				map[string]any{
					"200": responseRef("WebhookDeliveryList"),
					"404": errorResponse(),
				}),
		},
		prefix + "/notification-preferences": map[string]any{
			"post": op("createNotificationPreferences", "Create notification preferences for a sponsor address",
				nil,
				map[string]any{
					"201": map[string]any{"description": "Notification preferences created"},
					"400": errorResponse(),
					"409": errorResponse(),
				}),
		},
		prefix + "/notification-preferences/{address}": map[string]any{
			"get": op("getNotificationPreferences", "Get notification preferences for a sponsor address",
				[]map[string]any{pathParam("address", "Sponsor Stellar address")},
				map[string]any{
					"200": map[string]any{"description": "Notification preferences"},
					"400": errorResponse(),
					"404": errorResponse(),
				}),
			"put": op("updateNotificationPreferences", "Create or update notification preferences for a sponsor address",
				[]map[string]any{pathParam("address", "Sponsor Stellar address")},
				map[string]any{
					"200": map[string]any{"description": "Notification preferences updated"},
					"400": errorResponse(),
					"404": errorResponse(),
				}),
			"delete": op("deleteNotificationPreferences", "Delete notification preferences for a sponsor address",
				[]map[string]any{pathParam("address", "Sponsor Stellar address")},
				map[string]any{
					"204": map[string]any{"description": "Notification preferences deleted"},
					"400": errorResponse(),
					"404": errorResponse(),
				}),
		},
	}
	// Rate limiting applies to every documented route, so advertise 429 once
	// on each operation rather than repeating it in every literal above.
	for _, item := range paths {
		pathItem, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, op := range pathItem {
			operation, ok := op.(map[string]any)
			if !ok {
				continue
			}
			responses, ok := operation["responses"].(map[string]any)
			if !ok {
				continue
			}
			responses["429"] = errorResponse()
		}
	}
	return paths
}

func openAPISchemas() map[string]any {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	integer64 := func() map[string]any { return map[string]any{"type": "integer", "format": "int64"} }
	return map[string]any{
		"Error": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"type":   str(),
				"title":  str(),
				"status": integer(),
				"detail": str(),
				"error":  str(),
			},
			"required": []string{"type", "title", "status", "detail"},
		},
		"Problem": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"type":   str(),
				"title":  str(),
				"status": integer(),
				"detail": str(),
			},
		},
		"Status": map[string]any{
			"type":       "object",
			"properties": map[string]any{"status": str()},
		},
		"Readiness": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status":        str(),
				"reason":        str(),
				"lag_ledgers":   integer64(),
				"stale_seconds": nullable("integer", "int64"),
			},
		},
		"ServiceDescriptor": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service":     str(),
				"description": str(),
				"network":     str(),
				"endpoints":   map[string]any{"type": "array", "items": str()},
				"app":         str(),
				"repository":  str(),
			},
		},
		"Institution": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"address":       str(),
				"payout":        str(),
				"name":          str(),
				"country":       str(),
				"status":        str(),
				"registered_at": integer64(),
			},
		},
		"InstitutionPage": pageOf("Institution"),
		"InstitutionStats": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"address":        str(),
				"grants_total":   integer(),
				"terms_released": integer(),
				"terms_refunded": integer(),
				"total_released": integer64(),
				"dispute_rate":   map[string]any{"type": "number"},
			},
		},
		"Grant": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":      integer64(),
				"sponsor":       str(),
				"beneficiary":   str(),
				"institution":   str(),
				"token":         str(),
				"term_amount":   integer64(),
				"terms_total":   integer(),
				"next_term":     integer(),
				"status":        str(),
				"created_at":    integer64(),
				"locked_amount": integer64(),
			},
		},
		"Grants": arrayOf("Grant"),
		"GrantImportInput": map[string]any{
			"type": "object",
			"required": []string{
				"grant_id", "sponsor", "beneficiary", "institution", "token",
				"term_amount", "terms_total", "next_term", "status", "created_at",
			},
			"properties": map[string]any{
				"grant_id":    integer(),
				"sponsor":     str(),
				"beneficiary": str(),
				"institution": str(),
				"token":       str(),
				"term_amount": integer(),
				"terms_total": integer(),
				"next_term":   integer(),
				"status":      str(),
				"created_at":  integer(),
			},
		},
		"GrantImportItemResult": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"index":    integer(),
				"grant_id": integer(),
				"status":   str(),
				"error":    str(),
			},
		},
		"GrantImportResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"total":     integer(),
				"succeeded": integer(),
				"failed":    integer(),
				"results":   arrayOf("GrantImportItemResult"),
			},
		},
		"GrantPage": pageOf("Grant"),
		"DueTerm": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":      integer64(),
				"term_index":    integer(),
				"release_after": integer64(),
				"institution":   str(),
				"term_amount":   integer64(),
				"token":         str(),
			},
		},
		"DueTerms": map[string]any{
			"type":     "object",
			"required": []string{"items", "as_of"},
			"properties": map[string]any{
				"items": arrayOf("DueTerm"),
				"as_of": integer64(),
			},
		},
		"Term": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":      integer64(),
				"term_index":    integer(),
				"status":        str(),
				"attested_at":   integer64(),
				"release_after": integer64(),
			},
		},
		"Terms": arrayOf("Term"),
		"GrantLifecycleTransition": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"entity":           str(),
				"term_index":       nullable("integer", ""),
				"from_state":       nullable("string", ""),
				"to_state":         str(),
				"timestamp":        map[string]any{"type": "string", "format": "date-time"},
				"timestamp_source": str(),
				"actor":            nullable("string", ""),
				"duration_seconds": nullable("integer", ""),
				"ledger":           integer(),
				"event":            str(),
				"tx_hash":          str(),
			},
		},
		"GrantLifecycle": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":    integer(),
				"transitions": arrayOf("GrantLifecycleTransition"),
			},
		},
		"TermDetail": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":         integer(),
				"term_index":       integer(),
				"amount":           integer(),
				"status":           str(),
				"attested_at":      integer(),
				"dispute_window":   integer(),
				"release_after":    integer(),
				"release_eligible": map[string]any{"type": "boolean"},
			},
		},
		"Activity": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"event_id":         str(),
				"ledger":           integer64(),
				"ledger_closed_at": nullable("string", "date-time"),
				"tx_hash":          str(),
				"contract":         str(),
				"event":            str(),
				"payload":          map[string]any{},
				"seen_at":          map[string]any{"type": "string", "format": "date-time"},
				"event_xdr":        str(),
			},
		},
		"ActivityList": arrayOf("Activity"),
		"SearchResults": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"institutions": arrayOf("Institution"),
				"grants":       arrayOf("Grant"),
			},
		},
		"SubscriptionRequest": map[string]any{
			"type":     "object",
			"required": []string{"address", "target_type", "target_id", "channel"},
			"properties": map[string]any{
				"address":     str(),
				"target_type": str(),
				"target_id":   str(),
				"channel":     str(),
				"webhook_url": str(),
			},
		},
		"Subscription": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":          integer(),
				"address":     str(),
				"target_type": str(),
				"target_id":   str(),
				"channel":     str(),
				"webhook_url": str(),
				"created_at":  map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"SubscriptionList": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": arrayOf("Subscription"),
			},
		},
		"Notification": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              integer(),
				"subscription_id": integer(),
				"ledger":          integer(),
				"tx_hash":         str(),
				"contract":        str(),
				"event":           str(),
				"payload":         map[string]any{},
				"channel":         str(),
				"webhook_url":     str(),
				"status":          str(),
				"attempts":        integer(),
				"last_error":      str(),
				"created_at":      map[string]any{"type": "string", "format": "date-time"},
				"delivered_at":    nullable("string", "date-time"),
			},
		},
		"ActivityPage": pageOf("Activity"),
		"Stats": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"institutions_total": integer(),
				"institutions_live":  integer(),
				"grants_total":       integer(),
				"grants_active":      integer(),
				"terms_released":     integer(),
				"terms_disputed":     integer(),
				"terms_refunded":     integer(),
			},
		},
		"StatsTimeseries": map[string]any{
			"type":     "object",
			"required": []string{"days", "series"},
			"properties": map[string]any{
				"days": integer(),
				"series": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"date":     str(),
							"released": integer(),
							"disputed": integer(),
							"refunded": integer(),
						},
					},
				},
			},
		},
		"AdminAudit": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":            integer(),
				"at":            map[string]any{"type": "string", "format": "date-time"},
				"actor":         str(),
				"action":        str(),
				"method":        str(),
				"path":          str(),
				"ip":            str(),
				"forwarded_for": str(),
				"request_id":    str(),
				"body_sha256":   str(),
				"status":        integer(),
			},
		},
		"AdminAuditPage": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items":       arrayOf("AdminAudit"),
				"next_cursor": str(),
				"next_url":    str(),
			},
		},
		"WebhookCreateRequest": map[string]any{
			"type":     "object",
			"required": []string{"url"},
			"properties": map[string]any{
				"url":    str(),
				"events": map[string]any{"type": "array", "items": str()},
				"secret": str(),
			},
		},
		"WebhookSubscription": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":         integer(),
				"url":        str(),
				"secret":     str(),
				"events":     map[string]any{"type": "array", "items": str()},
				"active":     map[string]any{"type": "boolean"},
				"created_at": map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"WebhookSubscriptionList": map[string]any{
			"type":       "object",
			"properties": map[string]any{"items": arrayOf("WebhookSubscription")},
		},
		"WebhookDelivery": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":               integer(),
				"subscription_id":  integer(),
				"event":            str(),
				"grant_id":         integer(),
				"payload":          map[string]any{},
				"status":           str(),
				"attempts":         integer(),
				"last_status_code": integer(),
				"last_error":       str(),
				"next_attempt_at":  map[string]any{"type": "string", "format": "date-time"},
				"created_at":       map[string]any{"type": "string", "format": "date-time"},
				"delivered_at":     nullable("string", "date-time"),
			},
		},
		"WebhookDeliveryList": map[string]any{
			"type":       "object",
			"properties": map[string]any{"items": arrayOf("WebhookDelivery")},
		},
		"NotificationPreference": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sponsor_address": str(),
				"attestation":     map[string]any{"type": "boolean"},
				"dispute":         map[string]any{"type": "boolean"},
				"release":         map[string]any{"type": "boolean"},
				"expiry":          map[string]any{"type": "boolean"},
				"updated_at":      map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"NotificationPreferenceInput": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sponsor_address": str(),
				"attestation":     map[string]any{"type": "boolean"},
				"dispute":         map[string]any{"type": "boolean"},
				"release":         map[string]any{"type": "boolean"},
				"expiry":          map[string]any{"type": "boolean"},
			},
		},
		"IndexerStatus": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cursor_ledger":          integer64(),
				"chain_tip":              integer64(),
				"lag_ledgers":            integer64(),
				"updated_at":             nullable("string", "date-time"),
				"stale_seconds":          nullable("integer", "int64"),
				"last_gap_from":          nullable("integer", "int64"),
				"last_gap_to":            nullable("integer", "int64"),
				"last_gap_at":            nullable("string", "date-time"),
				"last_reconcile_at":      nullable("string", "date-time"),
				"last_reconcile_repairs": nullable("integer", "int64"),
			},
		},
	}
}

func responseRef(ref string) map[string]any {
	return map[string]any{
		"description": "Success",
		"content": map[string]any{
			"application/json": map[string]any{
				"schema": map[string]any{"$ref": "#/components/schemas/" + ref},
			},
		},
	}
}

// problemResponse documents the application/problem+json body returned for a
// rejected credential.
func problemResponse() map[string]any {
	return map[string]any{
		"description": "Authentication required or credentials rejected",
		"content": map[string]any{
			"application/problem+json": map[string]any{
				"schema": map[string]any{"$ref": "#/components/schemas/Problem"},
			},
		},
	}
}

func errorResponse() map[string]any {
	return map[string]any{
		"description": "RFC 7807 problem details",
		"content": map[string]any{
			"application/problem+json": map[string]any{
				"schema": map[string]any{"$ref": "#/components/schemas/Error"},
			},
		},
	}
}

// adminSecurity marks an operation as requiring an admin bearer token.
func adminSecurity() []map[string]any {
	return []map[string]any{{"adminToken": []string{}}}
}

func queryParam(name, desc string) map[string]any {
	return map[string]any{
		"name":        name,
		"in":          "query",
		"required":    false,
		"description": desc,
		"schema":      map[string]any{"type": "string"},
	}
}

func paginationParams() []map[string]any {
	return []map[string]any{
		pageLimitParam(),
		queryParam("cursor", "Opaque cursor returned as next_cursor on the previous page"),
	}
}

func pageLimitParam() map[string]any {
	return integerQueryParam("limit", "Page size (default 50, maximum 200)", map[string]any{
		"type": "integer", "default": 50, "minimum": 1, "maximum": 200,
	})
}

func integerQueryParam(name, desc string, schema map[string]any) map[string]any {
	return map[string]any{
		"name":        name,
		"in":          "query",
		"required":    false,
		"description": desc,
		"schema":      schema,
	}
}

func pathParam(name, desc string) map[string]any {
	schema := map[string]any{"type": "string"}
	if name == "id" {
		schema = map[string]any{"type": "integer", "format": "int64", "minimum": 0}
	}
	return map[string]any{
		"name":        name,
		"in":          "path",
		"required":    true,
		"description": desc,
		"schema":      schema,
	}
}

func pageOf(ref string) map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"items", "next_cursor", "next_url"},
		"properties": map[string]any{
			"items":       arrayOf(ref),
			"next_cursor": map[string]any{"type": "string"},
			"next_url":    map[string]any{"type": "string", "format": "uri-reference"},
		},
	}
}

func arrayOf(ref string) map[string]any {
	return map[string]any{
		"type":  "array",
		"items": map[string]any{"$ref": "#/components/schemas/" + ref},
	}
}

// nullable returns a 3.1-style nullable type (a union with null).
func nullable(t, format string) map[string]any {
	value := map[string]any{"type": t}
	if format != "" {
		value["format"] = format
	}
	return map[string]any{"anyOf": []any{value, map[string]any{"type": "null"}}}
}

// openapi serves the OpenAPI 3.1 document at GET /openapi.json.
func (s *Server) openapi(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, openAPISpec())
}
