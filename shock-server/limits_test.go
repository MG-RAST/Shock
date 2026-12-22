package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testStall = 300 * time.Millisecond

// stallServer serves h behind stallMiddleware(testStall) on a real
// connection, with no server-wide read or write timeout (as main does).
func stallServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(stallMiddleware(testStall)(h))
	t.Cleanup(srv.Close)
	return srv
}

func dial(t *testing.T, srv *httptest.Server) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// A client that stops sending its body fails the read after the stall time.
func TestStallBodyReadTimesOut(t *testing.T) {
	got := make(chan error, 1)
	srv := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		got <- err
	})
	c := dial(t, srv)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nonly a start")
	select {
	case err := <-got:
		ne, ok := err.(net.Error)
		if !ok || !ne.Timeout() {
			t.Fatalf("body read ended with %v, want a timeout", err)
		}
	case <-time.After(20 * testStall):
		t.Fatal("the read of a stalled body did not end")
	}
}

// A body that keeps arriving is read to its end even if the whole upload
// takes several times the stall time.
func TestStallSlowButMovingBodyIsRead(t *testing.T) {
	got := make(chan string, 1)
	srv := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		got <- fmt.Sprintf("%d %v", len(b), err)
	})
	c := dial(t, srv)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 12\r\n\r\n")
	for i := 0; i < 12; i++ {
		time.Sleep(testStall / 3)
		fmt.Fprint(c, "x")
	}
	select {
	case s := <-got:
		if s != "12 <nil>" {
			t.Fatalf("read %s, want all 12 bytes", s)
		}
	case <-time.After(20 * testStall):
		t.Fatal("handler did not finish")
	}
}

// Work of the server after the body was read is not a stall: the request's
// context stays alive and the response arrives.
func TestStallServerWorkAfterBodyIsNotAStall(t *testing.T) {
	srv := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		// a read after the end, as a parser may do
		r.Body.Read(make([]byte, 1))
		select {
		case <-r.Context().Done():
			http.Error(w, "context cancelled", http.StatusInternalServerError)
		case <-time.After(4 * testStall):
			fmt.Fprint(w, "done")
		}
	})
	resp, err := http.Post(srv.URL, "text/plain", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(b) != "done" {
		t.Fatalf("got %d %q, want 200 done", resp.StatusCode, b)
	}
}

// A pause of the server between two writes longer than the stall time does
// not fail the response, including its buffered end.
func TestStallPauseBetweenWritesIsNotAStall(t *testing.T) {
	srv := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "first ")
		time.Sleep(3 * testStall)
		fmt.Fprint(w, "second")
	})
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || string(b) != "first second" {
		t.Fatalf("got %q, %v", b, err)
	}
}

// The end of a response that the server only buffered is still sent when the
// handler returns long after writing it.
func TestStallBufferedEndSentAfterLongWork(t *testing.T) {
	srv := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "written early")
		time.Sleep(3 * testStall)
	})
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || string(b) != "written early" {
		t.Fatalf("got %q, %v", b, err)
	}
}

// A client that does not take the response fails the write after the stall
// time.
func TestStallResponseWriteTimesOut(t *testing.T) {
	got := make(chan error, 1)
	srv := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1<<20)
		var err error
		for i := 0; i < 4096 && err == nil; i++ { // up to 4 GiB
			_, err = w.Write(chunk)
		}
		got <- err
	})
	c := dial(t, srv)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	// read the status line only, then stop reading
	if _, err := bufio.NewReader(c).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err == nil {
			t.Fatal("all writes succeeded although the client did not read")
		}
	case <-time.After(40 * testStall):
		t.Fatal("the write to a client that does not read did not end")
	}
}

// drainFast shortens the time the server waits for the rest of a body after
// the answer.
func drainFast(t *testing.T) {
	t.Helper()
	old := drainTimeout
	t.Cleanup(func() { drainTimeout = old })
	drainTimeout = 200 * time.Millisecond
}

// closedAfterAnswer sends request (a body announced but not sent), reads the
// answer and reports whether the server then closes the connection.
func closedAfterAnswer(t *testing.T, srv *httptest.Server, request string) bool {
	t.Helper()
	c := dial(t, srv)
	fmt.Fprint(c, request)
	br := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := br.ReadString('\n'); err != nil {
		t.Errorf("no answer to %q: %v", strings.SplitN(request, "\r\n", 2)[0], err)
		return false
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err := io.Copy(io.Discard, br)
	// io.Copy returns nil at the end of the stream, a timeout if the server
	// kept the connection
	return err == nil
}

// A client that announces a body, gets its answer and never sends the body
// does not keep its connection: with and without a stall timeout, and also
// for an answer of the real router to a request without token.
func TestConnectionReleasedWhenBodyNeverComes(t *testing.T) {
	drainFast(t)
	early := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	})
	// an answer larger than the server's buffer is sent while the handler
	// still runs
	large := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("a"), 100000))
	})
	// reads what is there (or fails after the stall time), then answers
	partRead := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body.Read(make([]byte, 3))
		w.Write(bytes.Repeat([]byte("a"), 100000))
	})
	for name, h := range map[string]http.Handler{
		"stall timeout on":               stallMiddleware(time.Hour)(early),
		"stall timeout off":              stallMiddleware(0)(early),
		"large answer, timeout on":       stallMiddleware(time.Hour)(large),
		"large answer, timeout off":      stallMiddleware(0)(large),
		"body read in part, then answer": stallMiddleware(testStall)(partRead),
		"router":                         newRouter(),
	} {
		srv := httptest.NewServer(h)
		for _, req := range []string{
			"POST /node HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nstart",
			"GET /node/x HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\n\r\n",
			"POST /node HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n",
		} {
			if !closedAfterAnswer(t, srv, req) {
				t.Errorf("%s: connection still open after the answer to %q", name, strings.SplitN(req, "\r\n", 2)[0])
			}
		}
		srv.CloseClientConnections() // do not wait for one that stayed open
		srv.Close()
	}
}

// A connection is reused across requests with and without body, with idle
// times and handler times longer than drainTimeout: no deadline of one
// request reaches the next, and no request's context is cancelled.
func TestNoDeadlineLeftForNextRequest(t *testing.T) {
	drainFast(t)
	for name, d := range map[string]time.Duration{"stall timeout on": testStall, "stall timeout off": 0} {
		srv := httptest.NewServer(stallMiddleware(d)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			// longer than every deadline a request could leave behind
			select {
			case <-r.Context().Done():
				http.Error(w, "context cancelled", http.StatusInternalServerError)
			case <-time.After(3 * drainTimeout):
				fmt.Fprint(w, "ok")
			}
		})))
		c := dial(t, srv)
		br := bufio.NewReader(c)
		for i, req := range []string{
			"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbody",
			"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
			"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbody",
		} {
			time.Sleep(2 * drainTimeout) // idle on the connection
			fmt.Fprint(c, req)
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("%s, request %d: %v", name, i+1, err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s, request %d on the connection: %d %s", name, i+1, resp.StatusCode, b)
			}
		}
		srv.Close()
	}
}

// limitRequests serves max requests at a time and refuses the next with 503
// and Retry-After, then serves again when one has ended.
func TestLimitRequests(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	h := limitRequests(2)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
		}()
	}
	<-entered
	<-entered

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("third request: status %d, Retry-After %q; want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}

	close(release)
	wg.Wait()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("after the others ended: status %d, want 200", rec.Code)
	}
}

// The server built by main has a header and an idle timeout and no limit on
// the time of a whole request.
func TestAPIServerTimeouts(t *testing.T) {
	s := newAPIServer("127.0.0.1:0", http.NotFoundHandler())
	if s.ReadHeaderTimeout != readHeaderTimeout || s.IdleTimeout != idleTimeout {
		t.Fatalf("header timeout %v, idle timeout %v", s.ReadHeaderTimeout, s.IdleTimeout)
	}
	if s.ReadTimeout != 0 || s.WriteTimeout != 0 {
		t.Fatalf("whole-request timeouts set: read %v, write %v", s.ReadTimeout, s.WriteTimeout)
	}
}
