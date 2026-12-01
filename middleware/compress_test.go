package middleware

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestCompressor(t *testing.T) {
	r := chi.NewRouter()

	compressor := NewCompressor(5, "text/html", "text/css")
	if len(compressor.encoders) != 0 || len(compressor.pooledEncoders) != 2 {
		t.Errorf("gzip and deflate should be pooled")
	}

	compressor.SetEncoder("nop", func(w io.Writer, _ int) io.Writer {
		return w
	})

	if len(compressor.encoders) != 1 {
		t.Errorf("nop encoder should be stored in the encoders map")
	}

	r.Use(compressor.Handler)

	r.Get("/gethtml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("textstring"))
	})

	r.Get("/getcss", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("textstring"))
	})

	r.Get("/getplain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("textstring"))
	})

	ts := httptest.NewServer(r)
	defer ts.Close()

	tests := []struct {
		name              string
		path              string
		expectedEncoding  string
		acceptedEncodings []string
	}{
		{
			name:              "no expected encodings due to no accepted encodings",
			path:              "/gethtml",
			acceptedEncodings: nil,
			expectedEncoding:  "",
		},
		{
			name:              "no expected encodings due to content type",
			path:              "/getplain",
			acceptedEncodings: nil,
			expectedEncoding:  "",
		},
		{
			name:              "gzip is only encoding",
			path:              "/gethtml",
			acceptedEncodings: []string{"gzip"},
			expectedEncoding:  "gzip",
		},
		{
			name:              "gzip is preferred over deflate",
			path:              "/getcss",
			acceptedEncodings: []string{"gzip", "deflate"},
			expectedEncoding:  "gzip",
		},
		{
			name:              "deflate is used",
			path:              "/getcss",
			acceptedEncodings: []string{"deflate"},
			expectedEncoding:  "deflate",
		},
		{

			name:              "nop is preferred",
			path:              "/getcss",
			acceptedEncodings: []string{"nop, gzip, deflate"},
			expectedEncoding:  "nop",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, respString := testRequestWithAcceptedEncodings(t, ts, "GET", tc.path, tc.acceptedEncodings...)
			if respString != "textstring" {
				t.Errorf("response text doesn't match; expected:%q, got:%q", "textstring", respString)
			}
			if got := resp.Header.Get("Content-Encoding"); got != tc.expectedEncoding {
				t.Errorf("expected encoding %q but got %q", tc.expectedEncoding, got)
			}

		})

	}
}

func TestCompressorDefaultTextTypes(t *testing.T) {
	for _, contentType := range []string{"text/markdown", "text/csv", "text/vtt"} {
		t.Run(contentType, func(t *testing.T) {
			r := chi.NewRouter()
			r.Use(Compress(5))
			r.Get("/", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				w.Write([]byte("textstring"))
			})

			ts := httptest.NewServer(r)
			defer ts.Close()

			resp, body := testRequestWithAcceptedEncodings(t, ts, "GET", "/", "gzip")
			if body != "textstring" {
				t.Errorf("response text doesn't match; expected:%q, got:%q", "textstring", body)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
				t.Errorf("expected encoding %q but got %q", "gzip", got)
			}
		})
	}
}

func TestCompressorSkipsPartialContentRange(t *testing.T) {
	body := bytes.Repeat([]byte("report-chunk-001"), 64*1024)
	rangeHeader := "bytes=0-1048575/10485760"
	contentRange := "bytes 0-1048575/10485760"

	r := chi.NewRouter()
	r.Use(Compress(5, "text/csv"))
	r.Get("/reports/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Range", contentRange)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("ETag", `"report-1"`)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	})

	ts := httptest.NewServer(r)
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/reports/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Range", rangeHeader)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	gotBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusPartialContent)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want empty", got)
	}
	if got := resp.Header.Get("Content-Range"); got != contentRange {
		t.Errorf("Content-Range = %q, want %q", got, contentRange)
	}
	if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length = %q, want %q", got, strconv.Itoa(len(body)))
	}
	if got := resp.Header.Get("Vary"); got != "" {
		t.Errorf("Vary = %q, want empty for skipped 206", got)
	}
	if got := resp.Header.Get("ETag"); got != `"report-1"` {
		t.Errorf("ETag = %q, want unchanged %q", got, `"report-1"`)
	}
	if !bytes.Equal(gotBody, body) {
		t.Errorf("body length = %d, want %d", len(gotBody), len(body))
	}
}

func TestCompressorSkipsEmptyAndValidatorResponses(t *testing.T) {
	body := []byte("range-report-body")

	tests := []struct {
		name        string
		status      int
		headers     map[string]string
		body        []byte
		wantStatus  int
		wantBody    []byte
		wantHeaders map[string]string
	}{
		{
			name:       "partial content with content range",
			status:     http.StatusPartialContent,
			wantStatus: http.StatusPartialContent,
			headers: map[string]string{
				"Content-Type":   "text/csv",
				"Content-Range":  "bytes 0-16/100",
				"Content-Length": strconv.Itoa(len(body)),
				"ETag":           `"report-1"`,
			},
			body:     body,
			wantBody: body,
			wantHeaders: map[string]string{
				"Content-Range":  "bytes 0-16/100",
				"Content-Length": strconv.Itoa(len(body)),
				"ETag":           `"report-1"`,
			},
		},
		{
			name:       "not modified",
			status:     http.StatusNotModified,
			wantStatus: http.StatusNotModified,
			headers: map[string]string{
				"ETag": `"report-1"`,
			},
			wantHeaders: map[string]string{
				"ETag": `"report-1"`,
			},
		},
		{
			name:       "no content",
			status:     http.StatusNoContent,
			wantStatus: http.StatusNoContent,
			headers: map[string]string{
				"ETag": `"report-1"`,
			},
			wantHeaders: map[string]string{
				"ETag": `"report-1"`,
			},
		},
		{
			name:       "zero content length",
			status:     http.StatusOK,
			wantStatus: http.StatusOK,
			headers: map[string]string{
				"Content-Type":   "text/csv",
				"Content-Length": "0",
				"ETag":           `"report-1"`,
			},
			wantHeaders: map[string]string{
				"Content-Length": "0",
				"ETag":           `"report-1"`,
			},
		},
		{
			name:       "content range header",
			status:     http.StatusOK,
			wantStatus: http.StatusOK,
			headers: map[string]string{
				"Content-Type":   "text/csv",
				"Content-Range":  "bytes 0-16/100",
				"Content-Length": strconv.Itoa(len(body)),
				"ETag":           `"report-1"`,
			},
			body:     body,
			wantBody: body,
			wantHeaders: map[string]string{
				"Content-Range":  "bytes 0-16/100",
				"Content-Length": strconv.Itoa(len(body)),
				"ETag":           `"report-1"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compressor := NewCompressor(5, "text/csv")
			handler := compressor.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for key, value := range tt.headers {
					w.Header().Set(key, value)
				}
				w.WriteHeader(tt.status)
				if len(tt.body) > 0 {
					_, _ = w.Write(tt.body)
				}
			}))

			req := httptest.NewRequest(http.MethodGet, "/reports/1", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Errorf("Content-Encoding = %q, want empty", got)
			}
			if got := resp.Header.Get("Vary"); got != "" {
				t.Errorf("Vary = %q, want empty", got)
			}
			for key, want := range tt.wantHeaders {
				if got := resp.Header.Get(key); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			if !bytes.Equal(recorder.Body.Bytes(), tt.wantBody) {
				t.Errorf("body = %q, want %q", recorder.Body.Bytes(), tt.wantBody)
			}
		})
	}
}

func TestCompressorEncodingSpecificETag(t *testing.T) {
	const originalBody = "report content for encoding-specific validators"

	tests := []struct {
		name           string
		acceptEncoding string
		wantEncoding   string
		originalETag   string
		wantETag       string
	}{
		{
			name:           "gzip strong etag",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			originalETag:   `"report-1"`,
			wantETag:       `"report-1-gzip"`,
		},
		{
			name:           "deflate strong etag",
			acceptEncoding: "deflate",
			wantEncoding:   "deflate",
			originalETag:   `"report-1"`,
			wantETag:       `"report-1-deflate"`,
		},
		{
			name:           "gzip weak etag",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			originalETag:   `W/"report-1"`,
			wantETag:       `W/"report-1-gzip"`,
		},
		{
			name:           "gzip etag already encoding specific",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			originalETag:   `"report-1-gzip"`,
			wantETag:       `"report-1-gzip"`,
		},
		{
			name:           "identity keeps plain validator",
			acceptEncoding: "identity",
			wantEncoding:   "",
			originalETag:   `"report-1"`,
			wantETag:       `"report-1"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compressor := NewCompressor(5, "text/csv")
			handler := compressor.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/csv")
				w.Header().Set("ETag", tt.originalETag)
				w.Header().Set("Content-Length", strconv.Itoa(len(originalBody)))
				_, _ = w.Write([]byte(originalBody))
			}))

			req := httptest.NewRequest(http.MethodGet, "/reports/1", nil)
			req.Header.Set("Accept-Encoding", tt.acceptEncoding)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
			}
			if got := resp.Header.Get("Content-Encoding"); got != tt.wantEncoding {
				t.Errorf("Content-Encoding = %q, want %q", got, tt.wantEncoding)
			}
			if got := resp.Header.Get("ETag"); got != tt.wantETag {
				t.Errorf("ETag = %q, want %q", got, tt.wantETag)
			}
			if tt.wantEncoding != "" {
				if got := resp.Header.Get("Vary"); got != "Accept-Encoding" {
					t.Errorf("Vary = %q, want %q", got, "Accept-Encoding")
				}
				if got := resp.Header.Get("Content-Length"); got != "" {
					t.Errorf("Content-Length = %q, want removed for compressed response", got)
				}
				body := decodeResponseBody(t, resp)
				if body != originalBody {
					t.Errorf("decoded body = %q, want %q", body, originalBody)
				}
			} else if got := resp.Header.Get("Vary"); got != "" {
				t.Errorf("Vary = %q, want empty for identity", got)
			} else if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(originalBody)) {
				t.Errorf("Content-Length = %q, want %q", got, strconv.Itoa(len(originalBody)))
			} else if recorder.Body.String() != originalBody {
				t.Errorf("body = %q, want %q", recorder.Body.String(), originalBody)
			}
		})
	}
}

func TestCompressorWildcards(t *testing.T) {
	tests := []struct {
		name       string
		recover    string
		types      []string
		typesCount int
		wcCount    int
	}{
		{
			name:       "defaults",
			typesCount: len(defaultCompressibleContentTypes),
		},
		{
			name:       "no wildcard",
			types:      []string{"text/plain", "text/html"},
			typesCount: 2,
		},
		{
			name:    "invalid wildcard #1",
			types:   []string{"audio/*wav"},
			recover: "middleware/compress: Unsupported content-type wildcard pattern 'audio/*wav'. Only '<type>/*' supported",
		},
		{
			name:    "invalid wildcard #2",
			types:   []string{"application*/*"},
			recover: "middleware/compress: Unsupported content-type wildcard pattern 'application*/*'. Only '<type>/*' supported",
		},
		{
			name:    "catch-all wildcard #1",
			types:   []string{"*/*"},
			recover: "middleware/compress: Unsupported content-type wildcard pattern '*/*'. Only '<type>/*' supported",
		},
		{
			name:    "catch-all wildcard #2",
			types:   []string{"/*"},
			recover: "middleware/compress: Unsupported content-type wildcard pattern '/*'. Only '<type>/*' supported",
		},
		{
			name:    "valid wildcard",
			types:   []string{"text/*"},
			wcCount: 1,
		},
		{
			name:       "mixed",
			types:      []string{"audio/wav", "text/*"},
			typesCount: 1,
			wcCount:    1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if tt.recover == "" {
					tt.recover = "<nil>"
				}
				if r := recover(); tt.recover != fmt.Sprintf("%v", r) {
					t.Errorf("Unexpected value recovered: %v", r)
				}
			}()
			compressor := NewCompressor(5, tt.types...)
			if len(compressor.allowedTypes) != tt.typesCount {
				t.Errorf("expected %d allowedTypes, got %d", tt.typesCount, len(compressor.allowedTypes))
			}
			if len(compressor.allowedWildcards) != tt.wcCount {
				t.Errorf("expected %d allowedWildcards, got %d", tt.wcCount, len(compressor.allowedWildcards))
			}
		})
	}
}

func testRequestWithAcceptedEncodings(t *testing.T, ts *httptest.Server, method, path string, encodings ...string) (*http.Response, string) {
	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
		return nil, ""
	}
	if len(encodings) > 0 {
		encodingsString := strings.Join(encodings, ",")
		req.Header.Set("Accept-Encoding", encodingsString)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
		return nil, ""
	}

	respBody := decodeResponseBody(t, resp)
	defer resp.Body.Close()

	return resp, respBody
}

func decodeResponseBody(t *testing.T, resp *http.Response) string {
	var reader io.ReadCloser
	switch resp.Header.Get("Content-Encoding") {
	case "gzip":
		var err error
		reader, err = gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
	case "deflate":
		reader = flate.NewReader(resp.Body)
	default:
		reader = resp.Body
	}
	respBody, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
		return ""
	}
	reader.Close()

	return string(respBody)
}
