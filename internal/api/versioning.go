package api

import (
	"net/http"
	"strings"
)

// apiVersionV1 and apiVersionV2 are the API versions served under
// /api/<version>. v1 is the original contract; breaking changes ship under a
// new version prefix (v2) while the previous version stays unchanged for the
// deprecation overlap window documented in the OpenAPI spec.
const (
	apiVersionV1 = "v1"
	apiVersionV2 = "v2"
)

// versionMux is the router-level API version multiplexer. It reads the
// version segment from /api/<version>/... and delegates to the handler set
// built for that version. Unversioned /api/* requests go to the legacy
// handler set, which is an alias of v1 and is marked deprecated.
type versionMux struct {
	versions map[string]http.Handler
	legacy   http.Handler
}

// newVersionMux builds the multiplexer. Every version gets its own ServeMux,
// so adding a breaking change under v2 cannot alter any v1 route.
func (s *Server) newVersionMux() *versionMux {
	build := func(routes []route) http.Handler {
		mux := http.NewServeMux()
		for _, r := range routes {
			mux.HandleFunc(r.method+" "+r.pattern, r.handler)
		}
		return mux
	}
	return &versionMux{
		versions: map[string]http.Handler{
			apiVersionV1: build(s.versionedRoutes(apiVersionV1)),
			apiVersionV2: build(s.versionedRoutes(apiVersionV2)),
		},
		legacy: build(s.legacyAPIRoutes()),
	}
}

func (m *versionMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if version, ok := apiVersionFromPath(r.URL.Path); ok {
		h, known := m.versions[version]
		if !known {
			writeError(w, http.StatusNotFound, "unsupported API version: "+version)
			return
		}
		h.ServeHTTP(w, r)
		return
	}
	m.legacy.ServeHTTP(w, r)
}

// apiVersionFromPath extracts the version segment from an /api/<version>/...
// path and reports false for unversioned /api/* paths. A segment counts as a
// version when it is "v" followed by digits, so /api/v3/... is recognized and
// rejected as unsupported instead of falling through to the legacy routes.
func apiVersionFromPath(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/api/")
	if !ok {
		return "", false
	}
	seg, _, _ := strings.Cut(rest, "/")
	if len(seg) < 2 || seg[0] != 'v' {
		return "", false
	}
	for _, c := range seg[1:] {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return seg, true
}

// unversionedAPIPath strips an /api/<version> prefix so path-based rules
// (no-store, stream pass-through) apply the same to every API version. For
// example /api/v1/indexer becomes /api/indexer.
func unversionedAPIPath(path string) string {
	version, ok := apiVersionFromPath(path)
	if !ok {
		return path
	}
	return "/api" + strings.TrimPrefix(path, "/api/"+version)
}

// legacyDeprecationHeader marks responses on the unversioned /api/* routes as
// deprecated and points clients at the matching /api/v1 path.
func legacyDeprecationHeader(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Deprecation", "true")
		if rest, ok := strings.CutPrefix(r.URL.Path, "/api"); ok {
			w.Header().Set("Link", "</api/"+apiVersionV1+rest+`>; rel="successor-version"`)
		}
		next(w, r)
	}
}
