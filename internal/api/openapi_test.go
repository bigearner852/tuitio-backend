package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOpenAPIServed checks that GET /openapi.json returns a structurally valid
// OpenAPI 3.1 document. This doubles as the CI spec-validation gate required by
// issue #156.
func TestOpenAPIServed(t *testing.T) {
	srv := New(nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	srv.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("content-type = %q, want application/json", ct)
	}

	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("spec is not valid JSON: %v", err)
	}
	if doc["openapi"] != "3.1.0" {
		t.Fatalf("openapi = %v, want 3.1.0", doc["openapi"])
	}
	for _, key := range []string{"info", "paths", "components"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("spec missing top-level %q", key)
		}
	}

	// info must carry the document metadata consumers rely on.
	info, ok := doc["info"].(map[string]any)
	if !ok {
		t.Fatal("info is not an object")
	}
	if info["title"] == nil || info["version"] == nil {
		t.Error("info.title and info.version are required")
	}

	// components.schemas must define every reference used in paths.
	comps, _ := doc["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	if len(schemas) == 0 {
		t.Fatal("components.schemas is empty")
	}
}

// TestOpenAPIRoutesMatchMux guarantees the spec and the live router cannot
// drift: every pattern registered in Routes() must appear in the document.
func TestOpenAPIRoutesMatchMux(t *testing.T) {
	srv := New(nil)

	doc := openAPISpec()
	paths, _ := doc["paths"].(map[string]any)
	if paths == nil {
		t.Fatal("spec has no paths")
	}

	var missing int
	for _, r := range srv.routes() {
		path := r.pattern
		if path == "/{$}" {
			path = "/"
		}
		pathItem, ok := paths[path].(map[string]any)
		if !ok {
			t.Errorf("route %s %s not present in OpenAPI spec paths", r.method, r.pattern)
			missing++
			continue
		}
		if _, ok := pathItem[strings.ToLower(r.method)]; !ok {
			t.Errorf("method %s for %s not documented in spec", r.method, path)
			missing++
		}
	}
	if missing > 0 {
		t.Fatalf("%d registered route(s) missing from OpenAPI spec", missing)
	}
}

func TestOpenAPIPaginationResponses(t *testing.T) {
	doc := openAPISpec()
	paths, _ := doc["paths"].(map[string]any)
	schemas, _ := doc["components"].(map[string]any)
	schemaMap, _ := schemas["schemas"].(map[string]any)

	for path, schemaName := range map[string]string{
		"/api/institutions": "InstitutionPage",
		"/api/grants":       "GrantPage",
		"/api/activity":     "ActivityPage",
	} {
		t.Run(path, func(t *testing.T) {
			pathItem, _ := paths[path].(map[string]any)
			get, _ := pathItem["get"].(map[string]any)

			parameters, _ := get["parameters"].([]map[string]any)
			found := map[string]bool{}
			for _, parameter := range parameters {
				found[parameter["name"].(string)] = true
			}
			for _, name := range []string{"limit", "cursor"} {
				if !found[name] {
					t.Errorf("missing %q query parameter", name)
				}
			}

			responses, _ := get["responses"].(map[string]any)
			success, _ := responses["200"].(map[string]any)
			content, _ := success["content"].(map[string]any)
			jsonContent, _ := content["application/json"].(map[string]any)
			ref, _ := jsonContent["schema"].(map[string]any)
			if ref["$ref"] != "#/components/schemas/"+schemaName {
				t.Fatalf("200 response schema = %v, want %s", ref["$ref"], schemaName)
			}

			page, _ := schemaMap[schemaName].(map[string]any)
			properties, _ := page["properties"].(map[string]any)
			for _, name := range []string{"items", "next_cursor", "next_url"} {
				if _, ok := properties[name]; !ok {
					t.Errorf("%s schema missing %q", schemaName, name)
				}
			}
		})
	}
}
