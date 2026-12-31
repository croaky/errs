package errs

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/croaky/is"
)

func TestResponseHeaderLimit(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, tc := range []struct {
			size int
			ok   bool
		}{
			{maxResponseHeaderBytes - 4<<10, true},
			{maxResponseHeaderBytes + 8<<10, false},
		} {
			t.Run(fmt.Sprintf("h2=%t size=%d", h2, tc.size), func(t *testing.T) {
				is := is.New(t)
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Big", strings.Repeat("a", tc.size))
				}))
				srv.EnableHTTP2 = h2
				if h2 {
					srv.StartTLS()
				} else {
					srv.Start()
				}
				t.Cleanup(srv.Close)

				hc := defaultHTTPClient()
				if h2 {
					tr := hc.Transport.(*http.Transport)
					tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				}
				resp, err := hc.Get(srv.URL)
				if err == nil {
					resp.Body.Close()
					is.True(resp.ProtoMajor == 2 == h2)
				}
				is.True(err == nil == tc.ok)
			})
		}
	}
}

func TestDefaultHTTPClientOwnsTransport(t *testing.T) {
	is := is.New(t)
	tr := defaultHTTPClient().Transport.(*http.Transport)
	def := http.DefaultTransport.(*http.Transport)
	is.True(tr != def)
	is.True(def.MaxResponseHeaderBytes == int64(0))
	is.True(def.HTTP2 == nil || def.HTTP2.SendPingTimeout == 0)
}

// stuckBody blocks Read and Close until release closes, as an HTTP/2
// body does on a connection that stops reading.
type stuckBody struct{ release chan struct{} }

func (b stuckBody) Read([]byte) (int, error) { <-b.release; return 0, io.EOF }
func (b stuckBody) Close() error             { <-b.release; return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func shortBodyTimeout(t *testing.T) {
	old := bodyTimeout
	bodyTimeout = 20 * time.Millisecond
	t.Cleanup(func() { bodyTimeout = old })
}

func TestStalledBodyIsBoundedFailure(t *testing.T) {
	is := is.New(t)
	shortBodyTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	var requests atomic.Int64
	c := &client{httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: 200, Body: stuckBody{release}}, nil
	})}}
	build := func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, "http://example.invalid", nil)
	}

	for range maxStalled + 3 {
		is.True(!c.deliver("test", build))
	}
	// Once each slot holds a stalled goroutine, errs sends nothing.
	is.True(requests.Load() == int64(maxStalled))
}

// gate stops the client's reads of the server's bytes, and the
// server's reads of the client's bytes, when stalled.
type gate struct {
	net.Conn
	stall   *atomic.Bool
	release chan struct{}
}

func (g gate) Read(p []byte) (int, error) {
	if g.stall.Load() {
		<-g.release
	}
	return g.Conn.Read(p)
}

type gateListener struct {
	net.Listener
	mu      sync.Mutex
	conns   int
	stall   atomic.Bool
	release chan struct{}
}

// Accept stalls only the first connection, so a later one is healthy.
func (l *gateListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conns++
	if l.conns > 1 {
		return c, nil
	}
	return gate{c, &l.stall, l.release}, nil
}

func TestStalledHTTP2ConnectionIsReplaced(t *testing.T) {
	is := is.New(t)
	shortBodyTimeout(t)

	l := &gateListener{release: make(chan struct{})}
	var requests atomic.Int64
	done := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			// Send headers, leave the stream open, and stop reading.
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			l.stall.Store(true)
			<-done
		}
	}))
	l.Listener = srv.Listener
	srv.Listener = l
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(func() {
		close(done)
		close(l.release)
		srv.Close()
	})

	hc := defaultHTTPClient()
	tr := hc.Transport.(*http.Transport)
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.HTTP2.SendPingTimeout = 50 * time.Millisecond
	tr.HTTP2.PingTimeout = 50 * time.Millisecond
	t.Cleanup(tr.CloseIdleConnections)

	c := &client{httpClient: &hc}
	build := func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("{}"))
	}
	is.True(!c.deliver("test", build))

	deadline := time.Now().Add(5 * time.Second)
	for !c.deliver("test", build) {
		if time.Now().After(deadline) {
			t.Fatal("no delivery on a new connection")
		}
		time.Sleep(20 * time.Millisecond)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	is.True(l.conns > 1)
}
