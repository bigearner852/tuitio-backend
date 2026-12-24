package api

import "net/http"

// openAPISpec returns the OpenAPI 3.1 description of every route served by
// Routes. It is built in Go (rather than committed as a static file) so the
// route-coverage test in openapi_test.go can compare it against the live mux
// and fail if the two drift.
func openAPISpec() map[string]any {
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "Tuitio Backend API",
			"version":     "1.0.0",
			"description": "Indexer and REST API for Tuitio, a milestone-gated tuition escrow on Stellar (testnet).",
		},
		"servers": []map[string]any{
			{"url": "/", "description": "This service"},
		},
		"paths":      openAPIPaths(),
		"components": map[string]any{"schemas": openAPISchemas()},
	}
}

func openAPIPaths() map[string]any {
	return map[string]any{
		"/": map[string]any{
			"get": map[string]any{
				"summary":     "Service descriptor",
				"operationId": "getRoot",
				"responses":   map[string]any{"200": responseRef("ServiceDescriptor")},
			},
		},
		"/healthz": map[string]any{
			"get": map[string]any{
				"summary":     "Liveness probe (process up, database reachable)",
				"operationId": "getHealthz",
				"responses": map[string]any{
					"200": responseRef("Status"),
					"503": errorResponse(),
				},
			},
		},
		"/readyz": map[string]any{
			"get": map[string]any{
				"summary":     "Readiness probe (database reachable and indexer fresh)",
				"operationId": "getReadyz",
				"responses": map[string]any{
					"200": responseRef("Readiness"),
					"503": responseRef("Readiness"),
				},
			},
		},
		"/api/institutions": map[string]any{
			"get": map[string]any{
				"summary":     "List all registered institutions",
				"operationId": "listInstitutions",
				"responses":   map[string]any{"200": responseRef("Institutions")},
			},
		},
		"/api/institutions/{address}": map[string]any{
			"get": map[string]any{
				"summary":     "Get a single institution by Stellar address",
				"operationId": "getInstitution",
				"parameters":  []map[string]any{pathParam("address", "Stellar account address of the institution")},
				"responses": map[string]any{
					"200": responseRef("Institution"),
					"404": errorResponse(),
				},
			},
		},
		"/api/institutions/{address}/stats": map[string]any{
			"get": map[string]any{
				"summary":     "Per-institution grant and term totals aggregated in SQL",
				"operationId": "getInstitutionStats",
				"parameters":  []map[string]any{pathParam("address", "Stellar account address of the institution")},
				"responses": map[string]any{
					"200": responseRef("InstitutionStats"),
					"404": errorResponse(),
				},
			},
		},
		"/api/institutions/{address}/grants": map[string]any{
			"get": map[string]any{
				"summary":     "List the grants of one institution",
				"operationId": "listInstitutionGrants",
				"parameters": []map[string]any{
					pathParam("address", "Stellar account address of the institution"),
					queryParam("status", "Filter by grant status (e.g. active)"),
					queryParam("limit", "Page size (default 50, max 200)"),
					queryParam("cursor", "Opaque cursor from a previous page's next_cursor"),
				},
				"responses": map[string]any{
					"200": responseRef("GrantPage"),
					"400": errorResponse(),
					"404": errorResponse(),
				},
			},
		},
		"/api/grants": map[string]any{
			"get": map[string]any{
				"summary":     "List grants, optionally filtered",
				"operationId": "listGrants",
				"parameters": []map[string]any{
					queryParam("sponsor", "Filter by sponsor Stellar address"),
					queryParam("institution", "Filter by institution Stellar address"),
					queryParam("status", "Filter by grant status (e.g. active)"),
				},
				"responses": map[string]any{"200": responseRef("Grants")},
			},
		},
		"/api/grants/due": map[string]any{
			"get": map[string]any{
				"summary":     "Settlement queue: terms releasable now",
				"operationId": "listDueTerms",
				"parameters": []map[string]any{
					queryParam("as_of", "Unix timestamp to evaluate against (default: now)"),
					queryParam("limit", "Maximum number of entries to return (default 50)"),
				},
				"responses": map[string]any{
					"200": responseRef("DueTerms"),
					"400": errorResponse(),
				},
			},
		},
		"/api/grants/{id}": map[string]any{
			"get": map[string]any{
				"summary":     "Get a single grant by id",
				"operationId": "getGrant",
				"parameters":  []map[string]any{pathParam("id", "Numeric grant id")},
				"responses": map[string]any{
					"200": responseRef("Grant"),
					"400": errorResponse(),
					"404": errorResponse(),
				},
			},
		},
		"/api/grants/{id}/terms": map[string]any{
			"get": map[string]any{
				"summary":     "List the milestone terms of a grant",
				"operationId": "listTerms",
				"parameters":  []map[string]any{pathParam("id", "Numeric grant id")},
				"responses": map[string]any{
					"200": responseRef("Terms"),
					"400": errorResponse(),
					"404": errorResponse(),
				},
			},
		},
		"/api/grants/{id}/terms/{index}": map[string]any{
			"get": map[string]any{
				"summary":     "Get one milestone term with release eligibility",
				"operationId": "getTerm",
				"parameters": []map[string]any{
					pathParam("id", "Numeric grant id"),
					pathParam("index", "Zero-based term index"),
				},
				"responses": map[string]any{
					"200": responseRef("TermDetail"),
					"400": errorResponse(),
					"404": errorResponse(),
				},
			},
		},
		"/api/activity": map[string]any{
			"get": map[string]any{
				"summary":     "Recent indexed activity",
				"operationId": "listActivity",
				"parameters":  []map[string]any{queryParam("limit", "Maximum number of events to return (default 50)")},
				"responses":   map[string]any{"200": responseRef("ActivityList")},
			},
		},
		"/api/activity/stream": map[string]any{
			"get": map[string]any{
				"summary":     "Server-Sent Events stream of live indexed activity",
				"operationId": "streamActivity",
				"responses": map[string]any{
					"200": map[string]any{
						"description": "A text/event-stream of activity events",
						"content": map[string]any{
							"text/event-stream": map[string]any{
								"schema": map[string]any{"type": "string"},
							},
						},
					},
					"503": errorResponse(),
				},
			},
		},
		"/api/subscriptions": map[string]any{
			"get": map[string]any{
				"summary":     "List subscriptions, optionally filtered by subscriber address",
				"operationId": "listSubscriptions",
				"parameters":  []map[string]any{queryParam("address", "Filter by subscriber Stellar address")},
				"responses":   map[string]any{"200": responseRef("SubscriptionList")},
			},
			"post": map[string]any{
				"summary":     "Subscribe an address to updates on a grant or institution",
				"operationId": "createSubscription",
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/SubscriptionRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": responseRef("Subscription"),
					"201": responseRef("Subscription"),
					"400": errorResponse(),
					"404": errorResponse(),
				},
			},
		},
		"/api/subscriptions/{id}": map[string]any{
			"delete": map[string]any{
				"summary":     "Unsubscribe by deleting a subscription",
				"operationId": "deleteSubscription",
				"parameters":  []map[string]any{pathParam("id", "Numeric subscription id")},
				"responses": map[string]any{
					"204": map[string]any{"description": "Subscription deleted"},
					"400": errorResponse(),
					"404": errorResponse(),
				},
			},
		},
		"/api/subscriptions/stream": map[string]any{
			"get": map[string]any{
				"summary":     "Server-Sent Events stream of queued notifications for a subscriber",
				"operationId": "streamSubscriptionNotifications",
				"parameters":  []map[string]any{queryParam("address", "Subscriber Stellar address")},
				"responses": map[string]any{
					"200": map[string]any{
						"description": "A text/event-stream of notification events",
						"content": map[string]any{
							"text/event-stream": map[string]any{
								"schema": map[string]any{"type": "string"},
							},
						},
					},
					"400": errorResponse(),
					"503": errorResponse(),
				},
			},
		},
		"/api/stats": map[string]any{
			"get": map[string]any{
				"summary":     "Aggregate counts across the read model",
				"operationId": "getStats",
				"responses":   map[string]any{"200": responseRef("Stats")},
			},
		},
		"/api/indexer": map[string]any{
			"get": map[string]any{
				"summary":     "Indexer progress and skipped-history report",
				"operationId": "getIndexerStatus",
				"responses":   map[string]any{"200": responseRef("IndexerStatus")},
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
	}
}

func openAPISchemas() map[string]any {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	return map[string]any{
		"Error": map[string]any{
			"type":       "object",
			"properties": map[string]any{"error": str()},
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
				"lag_ledgers":   integer(),
				"stale_seconds": nullable("integer", ""),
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
				"registered_at": integer(),
			},
		},
		"Institutions": arrayOf("Institution"),
		"InstitutionStats": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"address":        str(),
				"grants_total":   integer(),
				"terms_released": integer(),
				"terms_refunded": integer(),
				"total_released": integer(),
				"dispute_rate":   map[string]any{"type": "number"},
			},
		},
		"Grant": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":      integer(),
				"sponsor":       str(),
				"beneficiary":   str(),
				"institution":   str(),
				"token":         str(),
				"term_amount":   integer(),
				"terms_total":   integer(),
				"next_term":     integer(),
				"status":        str(),
				"created_at":    integer(),
				"locked_amount": integer(),
			},
		},
		"Grants": arrayOf("Grant"),
		"GrantPage": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items":       arrayOf("Grant"),
				"next_cursor": str(),
				"next_url":    str(),
			},
		},
		"DueTerm": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":      integer(),
				"term_index":    integer(),
				"release_after": integer(),
				"institution":   str(),
				"term_amount":   integer(),
				"token":         str(),
			},
		},
		"DueTerms": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": arrayOf("DueTerm"),
				"as_of": integer(),
			},
		},
		"Term": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"grant_id":      integer(),
				"term_index":    integer(),
				"status":        str(),
				"attested_at":   integer(),
				"release_after": integer(),
			},
		},
		"Terms": arrayOf("Term"),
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
				"ledger":   integer(),
				"tx_hash":  str(),
				"contract": str(),
				"event":    str(),
				"payload":  map[string]any{},
				"seen_at":  map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"ActivityList": arrayOf("Activity"),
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
		"IndexerStatus": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cursor_ledger":          integer(),
				"chain_tip":              integer(),
				"lag_ledgers":            integer(),
				"updated_at":             nullable("string", "date-time"),
				"stale_seconds":          nullable("integer", ""),
				"last_gap_from":          nullable("integer", ""),
				"last_gap_to":            nullable("integer", ""),
				"last_gap_at":            nullable("string", "date-time"),
				"last_reconcile_at":      nullable("string", "date-time"),
				"last_reconcile_repairs": nullable("integer", ""),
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

func errorResponse() map[string]any {
	return map[string]any{
		"description": "Error",
		"content": map[string]any{
			"application/json": map[string]any{
				"schema": map[string]any{"$ref": "#/components/schemas/Error"},
			},
		},
	}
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

func pathParam(name, desc string) map[string]any {
	return map[string]any{
		"name":        name,
		"in":          "path",
		"required":    true,
		"description": desc,
		"schema":      map[string]any{"type": "string"},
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
	m := map[string]any{"type": []any{t, "null"}}
	if format != "" {
		m["format"] = format
	}
	return m
}

// openapi serves the OpenAPI 3.1 document at GET /openapi.json.
func (s *Server) openapi(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, openAPISpec())
}
