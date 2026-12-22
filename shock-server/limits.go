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

// drainTimeout is the time a client has to send what is left of a request
// body once the server answers without having read it all (an early error
// answer, a client that stopped sending). The server reads that rest before
// it sends the answer or closes the connection.
var drainTimeout = 30 * time.Second

// stallMiddleware fails a request whose client neither sends request body
// nor takes response data for d: every read of the body and every write of
// the response gets its own deadline. Time in which the server itself works
// (checking an upload, fetching a file from a remote location) does not
// count. d <= 0 means no such limit.
//
// With or without d, a body that the handler did not read to its end is
// awaited for drainTimeout only (see there). It is the outermost middleware,
// so that this holds for every answer.
func stallMiddleware(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			sw := &stallWriter{ResponseWriter: w, rc: rc, d: d}
			if r.Body != nil && r.Body != http.NoBody {
				sw.body = &stallBody{ReadCloser: r.Body, rc: rc, d: d}
				r.Body = sw.body
			}
			defer func() {
				// what the server still does on the connection after the
				// handler: it reads the rest of the body, then sends the
				// buffered end of the response
				if sw.bodyUnread() {
					rc.SetReadDeadline(time.Now().Add(drainTimeout))
				}
				if d > 0 {
					rc.SetWriteDeadline(time.Now().Add(max(d, 2*drainTimeout)))
				}
			}()
			next.ServeHTTP(sw, r)
		})
	}
}

// stallBody gives every Read its own deadline (with d > 0), which is cleared
// when the Read returns: it limits only the time a Read waits for the
// client. No read deadline may be left on the connection once the body is
// read: the server then waits there for the next request, and a deadline
// that expires ends that wait and cancels the context of the request, also
// for later requests on the connection.
type stallBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	d     time.Duration
	ended bool // a Read returned io.EOF: the body is read to its end
}

func (b *stallBody) Read(p []byte) (int, error) {
	if b.d > 0 {
		b.rc.SetReadDeadline(time.Now().Add(b.d))
		defer b.rc.SetReadDeadline(time.Time{})
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.ended = true
	}
	return n, err
}

// stallWriter gives every Write its own deadline (with d > 0). While the
// request body is not read to its end, a Write can make the server read the
// rest of it first; that read gets drainTimeout.
type stallWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	d    time.Duration
	body *stallBody // nil for a request without body
}

func (w *stallWriter) bodyUnread() bool { return w.body != nil && !w.body.ended }

func (w *stallWriter) Write(p []byte) (int, error) {
	if w.bodyUnread() {
		w.rc.SetReadDeadline(time.Now().Add(drainTimeout))
		defer w.rc.SetReadDeadline(time.Time{})
	}
	if w.d > 0 {
		w.rc.SetWriteDeadline(time.Now().Add(w.d))
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the server's ResponseWriter.
func (w *stallWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// stallTimeout is [Runtime] io_stall_timeout as a duration.
func stallTimeout() time.Duration {
	return time.Duration(conf.IO_STALL_TIMEOUT) * time.Second
}
