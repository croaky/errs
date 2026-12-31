package errs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

const (
	// maxResponseHeaderBytes limits the response headers that the
	// default client reads, on HTTP/1 and HTTP/2.
	maxResponseHeaderBytes = 64 << 10
	// maxStalled is how many goroutines one sender leaves on stalled
	// response bodies. When each one is stalled, the sender sends
	// nothing until one of them returns.
	maxStalled = 4
)

// bodyTimeout is how long an attempt waits to read and close a
// response body. http.Client.Timeout does not end a Read or a Close on
// a blocked HTTP/2 connection.
var bodyTimeout = 5 * time.Second

var errStalled = errors.New("response body stalled")

// defaultHTTPClient returns the client errs uses when the caller
// supplies none. It owns its transport, so it does not change
// http.DefaultTransport.
func defaultHTTPClient() http.Client {
	var t *http.Transport
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		t = def.Clone()
	} else {
		t = &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	}
	t.MaxResponseHeaderBytes = maxResponseHeaderBytes
	h2 := http.HTTP2Config{}
	if t.HTTP2 != nil {
		h2 = *t.HTTP2
	}
	// Close a connection that gets no frames or makes no write
	// progress. That releases each read that waits on it.
	h2.SendPingTimeout = 5 * time.Second
	h2.PingTimeout = 5 * time.Second
	h2.WriteByteTimeout = 5 * time.Second
	t.HTTP2 = &h2
	return http.Client{Timeout: 5 * time.Second, Transport: t}
}

// reply is what one attempt got from the server.
type reply struct {
	status     int
	retryAfter time.Duration
	readErr    error
}

// attempt sends req, then reads and closes the response body within
// bodyTimeout. slots holds one token for each goroutine that has not
// returned from a body, so its capacity bounds them. attempt returns
// errStalled when a body does not finish in time or no slot is free.
//
// It closes a 1xx response without a read. On 101 Switching Protocols,
// net/http hands over the raw connection, so a read can block forever.
func attempt(hc *http.Client, slots chan struct{}, req *http.Request) (reply, error) {
	select {
	case slots <- struct{}{}:
	default:
		return reply{}, errStalled
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	resp, err := hc.Do(req.WithContext(ctx))
	if err != nil {
		<-slots
		return reply{}, err
	}
	r := reply{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	done := make(chan error, 1)
	go func() {
		var readErr error
		if resp.StatusCode >= 200 {
			_, readErr = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		}
		resp.Body.Close()
		<-slots
		done <- readErr
	}()
	timer := time.NewTimer(bodyTimeout)
	defer timer.Stop()
	select {
	case r.readErr = <-done:
		return r, nil
	case <-timer.C:
	case <-req.Context().Done():
	}
	return r, errStalled
}
