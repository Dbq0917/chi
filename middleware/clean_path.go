package middleware

import (
	"net/http"
	"net/url"
	"path"

	"github.com/go-chi/chi/v5"
)

// CleanPath middleware will clean out double slash mistakes from a user's request path.
// For example, if a user requests /users//1 or //users////1 will both be treated as: /users/1
//
// The cleaned path is shared with the request itself: the routing context and the
// request URL (Path and RawPath) are all updated to the same result, so route
// handlers, signature verification and audit logging never disagree about the path
// that was actually routed. Cleaning runs on the escaped request path, so a
// percent-encoded slash such as %2F stays part of its segment instead of being
// expanded into an additional path level.
func CleanPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rctx := chi.RouteContext(r.Context())

		routePath := rctx.RoutePath
		if routePath == "" {
			// Prefer the escaped path so encoded separators (%2F) are treated as
			// segment data rather than real slashes.
			if r.URL.RawPath != "" {
				routePath = r.URL.RawPath
			} else {
				routePath = r.URL.Path
			}
			if routePath == "" {
				routePath = "/"
			}

			cleanedPath := path.Clean(routePath)
			rctx.RoutePath = cleanedPath
			syncCleanedRequestPath(r, cleanedPath, r.URL.RawPath != "")
		}

		next.ServeHTTP(w, r)
	})
}

// syncCleanedRequestPath writes the cleaned routing path back onto the request
// URL so that every downstream component observes the same path. When cleanedPath
// is the escaped form of the path (derived from URL.RawPath), it is decoded into
// URL.Path while URL.RawPath keeps the encoded hint; otherwise cleanedPath is
// already the decoded path and RawPath is cleared so EscapedPath applies the
// standard encoding. The request-target field used by some signature and audit
// code is refreshed as well.
func syncCleanedRequestPath(r *http.Request, cleanedPath string, escaped bool) {
	u := r.URL

	if escaped {
		decodedPath, err := url.PathUnescape(cleanedPath)
		if err != nil {
			// cleanedPath is derived from the request's own valid path, so this
			// cannot happen for a parsed request; keep the cleaned form as-is.
			u.Path = cleanedPath
			u.RawPath = ""
		} else {
			u.Path = decodedPath
			u.RawPath = ""
			if u.EscapedPath() != cleanedPath {
				u.RawPath = cleanedPath
			}
		}
	} else {
		u.Path = cleanedPath
		u.RawPath = ""
	}

	if r.RequestURI != "" {
		r.RequestURI = u.RequestURI()
	}
}
