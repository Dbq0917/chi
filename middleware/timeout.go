package middleware

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// Timeout is a middleware that cancels ctx after a given timeout and return
// a 504 Gateway Timeout error to the client.
//
// The handler runs in its own goroutine and the response is guarded by a
// mutex-protected writer. When the deadline is reached the request is finished
// immediately: the 504 status is written at once without waiting for the
// handler, the request context is cancelled so context-aware work (database
// queries, HTTP clients, select on ctx.Done(), ...) is interrupted, and every
// subsequent Write/WriteHeader/Flush from the stale handler goroutine is
// discarded so it cannot corrupt the response or trigger a superfluous
// WriteHeader.
//
// If the handler has already committed the response (called WriteHeader,
// Write or Flush) before the deadline, the status code can no longer be
// changed to 504; the connection is released anyway and further writes from
// the handler are discarded.
//
// Streaming output is preserved: when the underlying ResponseWriter
// implements http.Flusher, the wrapped writer implements it too and Flush
// calls pass straight through. Requests that finish before the timeout hit
// the underlying ResponseWriter directly, so their latency and response body
// are unchanged.
//
// Panics from the handler are re-panicked in the serving goroutine so that
// an outer Recoverer can handle them.
//
// ie. a route/handler may look like:
//
//	r.Get("/long", func(w http.ResponseWriter, r *http.Request) {
//		ctx := r.Context()
//		processTime := time.Duration(rand.Intn(4)+1) * time.Second
//
//		select {
//		case <-ctx.Done():
//			return
//
//		case <-time.After(processTime):
//			// The above channel simulates some hard work.
//		}
//
//		w.Write([]byte("done"))
//	})
func Timeout(timeout time.Duration) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		fn := func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()

			r = r.WithContext(ctx)

			tw := newTimeoutWriter(w)
			var handlerWriter http.ResponseWriter = tw
			if _, ok := w.(http.Flusher); ok {
				handlerWriter = &flushTimeoutWriter{tw}
			}

			done := make(chan struct{})
			panicChan := make(chan any, 1)
			go func() {
				defer func() {
					if p := recover(); p != nil {
						panicChan <- p
					}
				}()
				next.ServeHTTP(handlerWriter, r)
				close(done)
			}()

			select {
			case p := <-panicChan:
				panic(p)
			case <-done:
				return
			case <-ctx.Done():
				tw.timeout()
			}
		}
		return http.HandlerFunc(fn)
	}
}

// timeoutWriter guards an http.ResponseWriter so that it can be shared between
// the handler goroutine and the timeout deadline. Only one of them is allowed
// to write the status code, and all writes are dropped once the deadline has
// been reached.
type timeoutWriter struct {
	mu       sync.Mutex
	w        http.ResponseWriter
	h        http.Header
	code     int
	wrote    bool
	timedOut bool
}

func newTimeoutWriter(w http.ResponseWriter) *timeoutWriter {
	return &timeoutWriter{
		w: w,
		h: make(http.Header),
	}
}

func (tw *timeoutWriter) Header() http.Header {
	return tw.h
}

func (tw *timeoutWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	tw.writeHeader(code)
}

// writeHeader commits the status code to the underlying writer. The caller
// must hold tw.mu.
func (tw *timeoutWriter) writeHeader(code int) {
	if tw.timedOut || tw.wrote {
		return
	}
	tw.wrote = true
	tw.code = code
	tw.copyHeaderLocked()
	tw.w.WriteHeader(code)
}

// copyHeaderLocked copies the headers collected from the handler onto the
// underlying writer. The caller must hold tw.mu. This is only used on the
// normal (non-timeout) path, where the handler goroutine is the sole accessor
// of tw.h, so there is no concurrent map access.
func (tw *timeoutWriter) copyHeaderLocked() {
	dst := tw.w.Header()
	for key, values := range tw.h {
		dst[key] = values
	}
}

func (tw *timeoutWriter) Write(p []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		// Mirror net/http: the stale handler goroutine must not be able to
		// touch the response that has already been sent.
		return 0, http.ErrHandlerTimeout
	}
	if !tw.wrote {
		tw.writeHeader(http.StatusOK)
	}
	return tw.w.Write(p)
}

// timeout marks the deadline as reached and finishes the response. The caller
// goroutine returns right after this call; the handler keeps running in its
// own goroutine until it observes the cancelled context, but every write it
// makes from now on is discarded.
func (tw *timeoutWriter) timeout() {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return
	}
	tw.timedOut = true
	if !tw.wrote {
		// The handler's header map is deliberately not read here: the handler
		// goroutine may still be running and mutating it, and http.Header is a
		// plain map that cannot be locked from the outside. This mirrors the
		// standard library's http.TimeoutHandler.
		tw.w.WriteHeader(http.StatusGatewayTimeout)
	}
}

// Unwrap exposes the wrapped writer so http.NewResponseController can reach
// capabilities (Flush, Hijack, ...) of the underlying connection.
func (tw *timeoutWriter) Unwrap() http.ResponseWriter {
	return tw.w
}

// flushTimeoutWriter adds http.Flusher support to timeoutWriter while keeping
// the timeout guard. It is only used when the underlying writer is itself a
// http.Flusher, so streaming responses keep working unchanged.
type flushTimeoutWriter struct {
	*timeoutWriter
}

func (f *flushTimeoutWriter) Flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.timedOut {
		return
	}
	if !f.wrote {
		f.writeHeader(http.StatusOK)
	}
	f.w.(http.Flusher).Flush()
}

var _ http.Flusher = &flushTimeoutWriter{}
