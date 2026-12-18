package errs

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/croaky/is"
)

func (p perfPost) report(t *testing.T) perfDiagnostics {
	t.Helper()
	var d perfDiagnostics
	if err := json.Unmarshal([]byte(p.diagnostics), &d, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	want := ""
	if n := d.Drops.total(); n != 0 {
		want = fmt.Sprint(n)
	}
	if p.dropped != want || len(p.diagnostics) > 4096 {
		t.Fatalf("unexpected headers: dropped=%s diagnostics=%s", p.dropped, p.diagnostics)
	}
	return d
}

func TestRecordPool(t *testing.T) {
	is := is.New(t)
	srv := newPerfServer(t, 503)
	initPerf(t, srv)
	defer Flush(time.Second)
	for _, name := range []string{"", "_", "1", "BAD", "bad\n", "a/b", strings.Repeat("a", 33)} {
		RecordPool(PoolSample{Name: name})
	}
	RecordPool(PoolSample{Name: "bad", Busy: -1})
	RecordPool(PoolSample{Name: "bad", Dials: new(int64(-1))})
	is.Nil(active.Load().perf.Load())
	n := int64(0)
	RecordPool(PoolSample{Name: "read_1-a", Busy: 1})
	RecordPool(PoolSample{Name: "read_1-a", NewConnections: &n})
	n++
	posts := srv.wait(t, 3)
	is.Eq(posts[0].body, "[]")
	is.Eq(posts[0].diagnostics, posts[1].diagnostics)
	d := posts[0].report(t)
	is.True(regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(d.Process))
	is.Eq(d.At.Location(), time.UTC)
	is.True(strings.Contains(posts[0].diagnostics, `"pools":[{"name":"read_1-a","busy":0,"idle":0,"max":0,"new_connections":0}]`))
	is.True(strings.Contains(posts[0].diagnostics, `"queue_depth":0,"oldest_ms":0,"send_ms":0,"drops":{"queue_full":0,"invalid_time":0,"breaker":0,"delivery":0,"shutdown":0}`))
	RecordRequest(Request{Time: time.Now().Add(-time.Hour)})
	Flush(time.Second)
	posts = srv.received()
	for _, p := range posts[2:] {
		if p.diagnostics != "" {
			is.True(strings.Contains(p.diagnostics, `"pools":[]`))
			is.Eq(p.report(t).Process, d.Process)
		}
	}
}

func TestPoolLimits(t *testing.T) {
	is := is.New(t)
	srv := newPerfServer(t)
	initPerf(t, srv)
	n := int64(math.MaxInt64)
	for i := range 9 {
		RecordPool(PoolSample{
			Name: fmt.Sprintf("p%031d", i), Busy: math.MaxInt, Idle: math.MaxInt, Max: math.MaxInt,
			NewConnections: &n, EmptyAcquires: &n, CanceledAcquires: &n, Dials: &n, DialMicros: &n,
		})
	}
	n = 0
	Flush(time.Second)
	d := srv.received()[0].report(t)
	is.Eq(len(d.Pools), 8)
	for _, p := range d.Pools {
		is.Eq(*p.DialMicros, int64(math.MaxInt64))
	}
	d.Pools = append(d.Pools, d.Pools...)
	is.Eq(d.header(), "")
}

func TestPerfDropDeltas(t *testing.T) {
	is := is.New(t)
	srv := newPerfServer(t, 400, 409, 202)
	initPerf(t, srv)
	defer Flush(time.Second)
	RecordRequest(Request{Time: time.Now().Add(-2 * time.Hour)})
	RecordRequest(Request{Status: 200, Time: time.Now().Add(-time.Second)})
	posts := srv.wait(t, 4)
	d := posts[0].report(t)
	is.Eq(d.Drops, perfDrops{InvalidTime: 1})
	is.True(d.OldestMs >= 1000)
	for _, p := range posts[1:3] {
		d = p.report(t)
		is.Eq(d.Drops, perfDrops{InvalidTime: 1, Delivery: 1})
		is.True(d.SendMs > 0)
	}
	is.Eq(posts[3].dropped, "")
	is.Eq(DroppedRequests(), int64(2))
}

func TestPerfLostReplies(t *testing.T) {
	is := is.New(t)
	srv := newPerfServer(t)
	hc := rewriteTransport(srv.URL)
	tr := hc.Transport
	tries := 0
	hc.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := tr.RoundTrip(r)
		tries++
		if err == nil && tries <= perfTries {
			resp.Body.Close()
			return nil, io.ErrUnexpectedEOF
		}
		return resp, err
	})
	is.NoErr(Init(Options{DSN: testSockeyeDSN, HTTPClient: hc}))
	defer Flush(time.Second)
	RecordRequest(Request{Status: 200})
	posts := srv.wait(t, perfTries+1)
	for _, p := range posts[:perfTries] {
		is.Eq(p.key, posts[0].key)
		is.Eq(p.diagnostics, posts[0].diagnostics)
	}
	is.Eq(posts[perfTries].report(t).Drops, perfDrops{Delivery: 1})
	is.Eq(DroppedRequests(), int64(1))
}

func TestPerfBreakerAndStalePool(t *testing.T) {
	is := is.New(t)
	srv := newPerfServer(t)
	initPerf(t, srv)
	RecordPool(PoolSample{Name: "read"})
	s := active.Load().perf.Load()
	s.mu.Lock()
	s.pools[0].at = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	s.breakerMu.Lock()
	s.openUntil = time.Now().Add(time.Hour)
	s.breakerMu.Unlock()
	RecordRequest(Request{Status: 200})
	for deadline := time.Now().Add(time.Second); DroppedRequests() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	s.breakerMu.Lock()
	s.openUntil = time.Time{}
	s.breakerMu.Unlock()
	Flush(time.Second)
	d := srv.received()[0].report(t)
	is.Eq(d.Drops, perfDrops{Breaker: 1})
	is.Eq(len(d.Pools), 0)
}

func TestPerfShutdown(t *testing.T) {
	is := is.New(t)
	logs := captureLogs(t)
	srv := newPerfServer(t)
	gate := make(chan struct{})
	srv.gate = gate
	defer close(gate)
	initPerf(t, srv)
	RecordRequest(Request{Status: 200})
	srv.wait(t, 1)
	RecordRequest(Request{Status: 200})
	Flush(0)
	s := active.Load().perf.Load()
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Fatal("sender still waiting for a reply")
	}
	is.Eq(DroppedRequests(), int64(2))
	is.True(strings.Contains(logs.String(), "delivery=0 shutdown=2"))
	is.Eq(len(srv.received()), 1)
}

// Both producers restart eight seconds into the second minute. A delay
// moves each receipt after second 37 into the next minute.
func TestIdleCoverage(t *testing.T) {
	defer func(old time.Duration) { perfEvery = old }(perfEvery)
	for _, interval := range []time.Duration{10 * time.Second, 30 * time.Second} {
		perfEvery = interval
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			receipts := make(chan time.Duration, 32)
			producer := func() *client {
				c := &client{dsn: dsn{perfEndpoint: "http://example.test"}, httpClient: &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					if at := time.Since(start); at >= 97*time.Second && at < 120*time.Second {
						time.Sleep(23 * time.Second)
					}
					receipts <- time.Since(start)
					return &http.Response{StatusCode: 202, Body: http.NoBody}, nil
				})}}
				c.perfSender()
				return c
			}
			stop := func(c *client) {
				s := c.perf.Load()
				s.close()
				<-s.done
				s.finish()
			}
			time.Sleep(40 * time.Second)
			a, b := producer(), producer()
			time.Sleep(28 * time.Second)
			stop(a)
			stop(b)
			a, b = producer(), producer()
			time.Sleep(59 * time.Second)
			stop(a)
			stop(b)
			close(receipts)
			covered := false
			for at := range receipts {
				if at >= time.Minute && at < 2*time.Minute {
					covered = true
				}
			}
			if covered != (interval == 10*time.Second) {
				t.Fatalf("interval %v: middle minute covered = %t", interval, covered)
			}
		})
	}
}

func BenchmarkPerfDiagnostics(b *testing.B) {
	d := perfDiagnostics{Process: perfProcess, At: time.Now().UTC(), Pools: []PoolSample{{Name: "read", Busy: 1, Idle: 2, Max: 4}}}
	b.ReportAllocs()
	b.SetBytes(int64(len(d.header())))
	for b.Loop() {
		d.header()
	}
}
