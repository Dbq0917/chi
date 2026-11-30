package middleware

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// headerCountingWriter records how many times WriteHeader reaches the
// underlying ResponseWriter.
type headerCountingWriter struct {
	http.ResponseWriter
	headerCalls int
}

func (w *headerCountingWriter) WriteHeader(code int) {
	w.headerCalls++
	w.ResponseWriter.WriteHeader(code)
}

func (w *headerCountingWriter) Flush() {
	w.ResponseWriter.(http.Flusher).Flush()
}

var _ http.Flusher = &headerCountingWriter{}

// nonFlushingWriter hides the Flusher method of the embedded writer.
type nonFlushingWriter struct {
	http.ResponseWriter
}

// wrappedTimeoutWriter mirrors how the Timeout middleware wraps writers.
func wrappedTimeoutWriter(w http.ResponseWriter) http.ResponseWriter {
	tw := newTimeoutWriter(w)
	if _, ok := w.(http.Flusher); ok {
		return &flushTimeoutWriter{tw}
	}
	return tw
}

func TestTimeoutNormalRequestUnchanged(t *testing.T) {
	handler := Timeout(time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Custom", "kept")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("hello world"))
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d", rec.Code)
	}
	if body := rec.Body.String(); body != "hello world" {
		t.Fatalf("expected body %q, got %q", "hello world", body)
	}
	if got := rec.Header().Get("X-Custom"); got != "kept" {
		t.Fatalf("expected custom header to be preserved, got %q", got)
	}
}

func TestTimeoutReturns504WithoutWaitingForHandler(t *testing.T) {
	const (
		timeout      = 50 * time.Millisecond
		handlerSleep = 2 * time.Second
	)

	handlerDone := make(chan struct{})
	handler := Timeout(timeout)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulates a slow query that ignores the request context, then keeps
		// writing after the response has already been sent.
		time.Sleep(handlerSleep)
		close(handlerDone)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("late body"))
	}))

	var errLog bytes.Buffer
	srv := httptest.NewServer(handler)
	srv.Config.ErrorLog = log.New(&errLog, "", 0)
	defer srv.Close()

	start := time.Now()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()
	elapsed := time.Since(start)

	if res.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if len(body) != 0 {
		t.Fatalf("expected empty 504 body, got %q", body)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("request took %v, expected to return near the %v timeout", elapsed, timeout)
	}
	if strings.Contains(errLog.String(), "superfluous response.WriteHeader") {
		t.Fatalf("superfluous WriteHeader logged: %s", errLog.String())
	}

	select {
	case <-handlerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("handler goroutine never finished")
	}
}

func TestTimeoutWritesStatusOnlyOnce(t *testing.T) {
	handler := Timeout(50 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Slow handler that does not cooperate with the context deadline.
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("late"))
	}))

	rec := httptest.NewRecorder()
	cw := &headerCountingWriter{ResponseWriter: rec}
	handler.ServeHTTP(cw, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d", rec.Code)
	}
	if cw.headerCalls != 1 {
		t.Fatalf("expected exactly 1 WriteHeader on underlying writer, got %d", cw.headerCalls)
	}
	if body := rec.Body.String(); body != "" {
		t.Fatalf("expected empty body, got %q", body)
	}
}

func TestTimeout504DoesNotReadHandlerHeaderMap(t *testing.T) {
	// The timed-out response must not touch the handler's header map, which the
	// still-running handler may be mutating (same guarantee as
	// http.TimeoutHandler); run under -race to verify this.
	handler := Timeout(50 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Trace", "abc123")
		time.Sleep(2 * time.Second)
		w.Header().Set("X-Late", "must-not-appear")
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d", res.StatusCode)
	}
	if got := res.Header.Get("X-Late"); got != "" {
		t.Fatalf("late handler header leaked onto the 504: %q", got)
	}
}

func TestTimeoutFlusherIsTransparent(t *testing.T) {
	handler := Timeout(2 * time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl.Flush()
		_, _ = w.Write([]byte("chunk1\n"))
		fl.Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte("chunk2\n"))
		fl.Flush()
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != "chunk1\nchunk2\n" {
		t.Fatalf("streaming body mismatch, got %q", body)
	}
}

func TestTimeoutFlushAfterDeadlineIsDropped(t *testing.T) {
	handler := Timeout(50 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		_, _ = w.Write([]byte("before"))
		fl.Flush()
		// Ignore the cancelled context and keep writing past the deadline.
		time.Sleep(2 * time.Second)
		_, _ = w.Write([]byte("after"))
		fl.Flush()
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()

	// Wait until the flushed prefix has actually been delivered, well before
	// the deadline.
	buf := make([]byte, len("before"))
	if _, err := io.ReadFull(res.Body, buf); err != nil {
		t.Fatalf("reading flushed prefix failed: %v", err)
	}
	if string(buf) != "before" {
		t.Fatalf("expected flushed prefix to survive, got %q", buf)
	}

	// Everything arriving after the deadline must come from the server closing
	// the connection; the late write must have been discarded.
	rest, _ := io.ReadAll(res.Body)
	if strings.Contains(string(rest), "after") {
		t.Fatalf("late write after timeout leaked into response: %q", rest)
	}
}

func TestTimeoutWrapperFlusherInterface(t *testing.T) {
	withFlusher := wrappedTimeoutWriter(httptest.NewRecorder())
	if _, ok := withFlusher.(http.Flusher); !ok {
		t.Fatal("expected wrapper to expose http.Flusher when the underlying writer does")
	}

	without := wrappedTimeoutWriter(&nonFlushingWriter{ResponseWriter: httptest.NewRecorder()})
	if _, ok := without.(http.Flusher); ok {
		t.Fatal("wrapper must not expose http.Flusher when the underlying writer does not")
	}
}

func TestTimeoutHeadersCommittedBeforeDeadline(t *testing.T) {
	handler := Timeout(50 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		// Keep going past the deadline with the response already committed,
		// ignoring the context like a non-cooperative handler would.
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("late"))
	}))

	var errLog bytes.Buffer
	srv := httptest.NewServer(handler)
	srv.Config.ErrorLog = log.New(&errLog, "", 0)
	defer srv.Close()

	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("expected committed status 202 to be kept, got %d", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != "partial" {
		t.Fatalf("expected only the committed body, got %q", body)
	}
	if strings.Contains(errLog.String(), "superfluous WriteHeader") {
		t.Fatalf("superfluous WriteHeader logged: %s", errLog.String())
	}
}

func TestTimeoutPanicPropagates(t *testing.T) {
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})
	handler := Recoverer(Timeout(50 * time.Millisecond)(panicking))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected Recoverer to turn panic into 500, got %d", rec.Code)
	}
}

func TestTimeoutConcurrentRequests(t *testing.T) {
	handler := Timeout(50 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A handler that never cooperates with the context: every request
		// must still be released by the deadline regardless of concurrency.
		time.Sleep(2 * time.Second)
		_, _ = w.Write([]byte("late"))
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	const n = 20
	var wg sync.WaitGroup
	statuses := make(chan int, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := http.Get(srv.URL)
			if err != nil {
				t.Errorf("request failed: %v", err)
				return
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
			statuses <- res.StatusCode
		}()
	}
	close(start)
	wg.Wait()
	close(statuses)

	for code := range statuses {
		if code != http.StatusGatewayTimeout {
			t.Fatalf("expected all requests to get 504, got %d", code)
		}
	}
}

func TestTimeoutUnwrapFlush(t *testing.T) {
	base := httptest.NewRecorder()
	tw := wrappedTimeoutWriter(base)
	rc := http.NewResponseController(tw)
	// Unwrap must reach the concrete recorder; Flush via ResponseController
	// should not error.
	if err := rc.Flush(); err != nil {
		t.Fatalf("expected ResponseController.Flush to reach the underlying writer, got %v", err)
	}
}

func TestTimeoutHijackerReachableViaUnwrap(t *testing.T) {
	shared := bytes.NewBuffer(nil)
	client := &fakeConn{readBuf: shared}
	server := &fakeConn{readBuf: shared}

	base := &hijackableWriter{conn: server}
	tw := wrappedTimeoutWriter(base)
	rc := http.NewResponseController(tw)

	conn, _, err := rc.Hijack()
	if err != nil {
		t.Fatalf("expected Hijack to reach the underlying writer, got %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprint(conn, "hijacked"); err != nil {
		t.Fatalf("write on hijacked connection failed: %v", err)
	}
	if got := client.readBuf.String(); got != "hijacked" {
		t.Fatalf("expected hijacked payload, got %q", got)
	}
}

type hijackableWriter struct {
	conn net.Conn
}

func (h *hijackableWriter) Header() http.Header { return make(http.Header) }
func (h *hijackableWriter) Write([]byte) (int, error) {
	return 0, nil
}
func (h *hijackableWriter) WriteHeader(int) {}
func (h *hijackableWriter) Flush()          {}
func (h *hijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

var (
	_ http.ResponseWriter = &hijackableWriter{}
	_ http.Hijacker       = &hijackableWriter{}
	_ http.Flusher        = &hijackableWriter{}
)

// fakeConn is an in-memory net.Conn: writes land in a buffer that the other
// end can inspect without any blocking.
type fakeConn struct {
	readBuf *bytes.Buffer
	closed  bool
}

func (c *fakeConn) Read(b []byte) (int, error) {
	if c.readBuf == nil {
		c.readBuf = bytes.NewBuffer(nil)
	}
	return c.readBuf.Read(b)
}

func (c *fakeConn) Write(b []byte) (int, error) {
	if c.readBuf == nil {
		c.readBuf = bytes.NewBuffer(nil)
	}
	return c.readBuf.Write(b)
}

func (c *fakeConn) Close() error                     { c.closed = true; return nil }
func (c *fakeConn) LocalAddr() net.Addr              { return nil }
func (c *fakeConn) RemoteAddr() net.Addr             { return nil }
func (c *fakeConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeConn) SetWriteDeadline(time.Time) error { return nil }

var _ net.Conn = &fakeConn{}
