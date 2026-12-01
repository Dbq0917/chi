package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestCleanPath(t *testing.T) {
	r := chi.NewRouter()
	r.Use(CleanPath)
	r.Get("/users/1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/users////1", nil)
	r.ServeHTTP(w, req)

	if w.Result().StatusCode != http.StatusOK {
		t.Errorf("clean path: unexpected response code: %v", w.Result().StatusCode)
	}
}

// TestCleanPathEncodedSlashWithParentTraversal reproduces the download-entry
// incident: a request carries an encoded slash (%2F, which is segment data and
// must not create a new path level) together with a real parent hop (/../).
// After CleanPath the router matches the cleaned path, and the path observed by
// the handler - as well as by the signature and audit middleware downstream of
// CleanPath - must be that same cleaned path, consistent with the /download/*
// route pattern.
func TestCleanPathEncodedSlashWithParentTraversal(t *testing.T) {
	r := chi.NewRouter()
	r.Use(CleanPath)

	var signedPath, auditedPath, handlerPath, handlerEscapedPath, handlerRequestURI string
	var wildcardValue, routePattern string

	// Stand in for the signature verification and audit middleware mounted on
	// the download entry: both must sign/log the single cleaned path.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			signedPath = r.URL.Path
			next.ServeHTTP(w, r)
			auditedPath = r.URL.Path
		})
	})

	r.Get("/download/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerPath = r.URL.Path
		handlerEscapedPath = r.URL.EscapedPath()
		handlerRequestURI = r.RequestURI
		wildcardValue = chi.URLParam(r, "*")
		routePattern = r.Pattern
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/download/a%2Fb/../c", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("clean path: unexpected response code: %v, body: %s", rec.Code, rec.Body.String())
	}

	const wantPath = "/download/c"
	if handlerPath != wantPath {
		t.Errorf("handler saw URL.Path = %q, want cleaned path %q", handlerPath, wantPath)
	}
	if handlerEscapedPath != wantPath {
		t.Errorf("handler saw EscapedPath() = %q, want cleaned path %q", handlerEscapedPath, wantPath)
	}
	if req.URL.RawPath != "" {
		t.Errorf("URL.RawPath = %q, want empty because the cleaned path uses canonical encoding", req.URL.RawPath)
	}
	if handlerRequestURI != wantPath {
		t.Errorf("handler saw RequestURI = %q, want cleaned request target %q", handlerRequestURI, wantPath)
	}
	if wildcardValue != "c" {
		t.Errorf("route wildcard value = %q, want %q", wildcardValue, "c")
	}
	if routePattern != "/download/*" {
		t.Errorf("handler route pattern = %q, want %q", routePattern, "/download/*")
	}
	if signedPath != wantPath || auditedPath != wantPath {
		t.Errorf("signature/audit paths = %q/%q, want both %q", signedPath, auditedPath, wantPath)
	}
}

// TestCleanPathEncodedSlashSurvivesCleaning ensures that an encoded slash in a
// segment which survives path cleaning stays encoded in the escaped path and
// still corresponds to the decoded ordinary path.
func TestCleanPathEncodedSlashSurvivesCleaning(t *testing.T) {
	r := chi.NewRouter()
	r.Use(CleanPath)

	var ordinaryPath, escapedPath, rawPath, requestURI, wildcardValue string

	r.Get("/download/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ordinaryPath = r.URL.Path
		escapedPath = r.URL.EscapedPath()
		rawPath = r.URL.RawPath
		requestURI = r.RequestURI
		wildcardValue = chi.URLParam(r, "*")
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/download/feat/../a%2Fb", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("clean path: unexpected response code: %v, body: %s", rec.Code, rec.Body.String())
	}

	const wantEscaped = "/download/a%2Fb"
	const wantDecoded = "/download/a/b"
	if escapedPath != wantEscaped {
		t.Errorf("EscapedPath() = %q, want %q (%%2F must stay an encoded segment)", escapedPath, wantEscaped)
	}
	if rawPath != wantEscaped {
		t.Errorf("URL.RawPath = %q, want %q", rawPath, wantEscaped)
	}
	if ordinaryPath != wantDecoded {
		t.Errorf("URL.Path = %q, want decoded form %q of the cleaned escaped path", ordinaryPath, wantDecoded)
	}
	if requestURI != wantEscaped {
		t.Errorf("RequestURI = %q, want %q", requestURI, wantEscaped)
	}
	if wildcardValue != "a%2Fb" {
		t.Errorf("route wildcard value = %q, want %q (encoded slash is one segment)", wildcardValue, "a%2Fb")
	}
}
