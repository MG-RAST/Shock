package main

import (
	"io"
	"net/http"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/responder"
)

// Timeouts of the API server. A transfer may take hours, so there is no limit
// on the time of a whole request; stallMiddleware limits the time without
// progress instead.
const (
	// readHeaderTimeout is the time a client has to send the request line
	// and headers.
	readHeaderTimeout = 30 * time.Second
	// idleTimeout is the time a keep-alive connection may wait for its next
	// request.
	idleTimeout = 2 * time.Minute
)

// maxHeaderBytes is the most a request line and its headers may take (the
// logged part of them is shorter still, see request.MaxLogURIBytes).
const maxHeaderBytes = 64 << 10

// busyRetryAfter is the Retry-After value (seconds) sent with the 503 of
// limitRequests.
const busyRetryAfter = "10"

// limitRequests answers 503 with Retry-After while max requests are being
// served; a request is never queued. max <= 0 means no limit.
func limitRequests(max int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if max <= 0 {
			return next
		}
		slots := make(chan struct{}, max)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				next.ServeHTTP(w, r)
			default:
				w.Header().Set("Retry-After", busyRetryAfter)
				responder.RespondWithError(w, r, http.StatusServiceUnavailable, "the server is serving its maximum number of requests ([Runtime] max_requests); retry later")
			}
		})
	}
}

// stallMiddleware fails a request whose client neither sends request body
// nor takes response data for d: every read of the body and every write of
// the response gets its own deadline. Time in which the server itself works
// (checking an upload, fetching a file from a remote location) does not
// count. d <= 0 means no limit.
func stallMiddleware(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if d <= 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = &stallBody{ReadCloser: r.Body, rc: rc, d: d}
			}
			next.ServeHTTP(&stallWriter{ResponseWriter: w, rc: rc, d: d}, r)
			// for what the server still sends after the handler (the
			// buffered end of the response)
			rc.SetWriteDeadline(time.Now().Add(d))
		})
	}
}

// stallBody gives every Read its own deadline, which is cleared when the
// Read returns: it limits only the time a Read waits for the client, not
// what the server reads from the connection later (after the body it waits
// there for the next request, and an expired deadline would end that wait
// and cancel the context of a request whose handler is still working).
type stallBody struct {
	io.ReadCloser
	rc *http.ResponseController
	d  time.Duration
}

func (b *stallBody) Read(p []byte) (int, error) {
	b.rc.SetReadDeadline(time.Now().Add(b.d))
	n, err := b.ReadCloser.Read(p)
	b.rc.SetReadDeadline(time.Time{})
	return n, err
}

// stallWriter gives every Write its own deadline.
type stallWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
	d  time.Duration
}

func (w *stallWriter) Write(p []byte) (int, error) {
	w.rc.SetWriteDeadline(time.Now().Add(w.d))
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the server's ResponseWriter.
func (w *stallWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// stallTimeout is [Runtime] io_stall_timeout as a duration.
func stallTimeout() time.Duration {
	return time.Duration(conf.IO_STALL_TIMEOUT) * time.Second
}
