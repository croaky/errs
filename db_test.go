package errs

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/croaky/is"
)

func TestDBStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		ctx, s := WithDBStats(t.Context())
		is.True(DBStatsFrom(ctx) == s)
		q := s.StartQuery()
		time.Sleep(time.Millisecond)
		q2 := s.StartQuery()
		time.Sleep(time.Millisecond)
		w := s.StartAcquire()
		time.Sleep(time.Millisecond)
		w2 := s.StartAcquire()
		q2()
		q2()
		time.Sleep(time.Millisecond)
		q()
		time.Sleep(time.Millisecond)
		w2()
		w()
		var r Request
		s.Apply(&r)
		is.True(r.DBTimed)
		is.Eq(r.DB, 6*time.Millisecond)
		is.Eq(r.Acquire, 5*time.Millisecond)
		is.Eq(*r.Elapsed, DBElapsed{QueryOnly: 2 * time.Millisecond, WaitOnly: time.Millisecond, QueryAndWait: 2 * time.Millisecond})
		is.Eq(*r.DBStats, DBMetrics{Queries: 2, Acquires: 2, PeakQueries: 2, PeakWaits: 2, LongestQuery: 4 * time.Millisecond})
		r.DBStats.Queries = 0
		s.StartQuery()()
		s.Apply(&r)
		is.Eq(r.DBStats.Queries, 2)
	})
}

func TestDBStatsUnavailable(t *testing.T) {
	is := is.New(t)
	missing := DBStatsFrom(t.Context())
	is.Nil(missing)
	missing.StartQuery()()
	missing.StartAcquire()()
	missing.Incomplete()
	_, partial := WithDBStats(t.Context())
	partial.StartQuery()()
	partial.Incomplete()
	_, active := WithDBStats(t.Context())
	end := active.StartAcquire()
	for _, s := range []*DBStats{missing, partial, active} {
		r := Request{DBTimed: true, DB: 1, Acquire: 1, Elapsed: &DBElapsed{}, DBStats: &DBMetrics{}}
		s.Apply(&r)
		is.Eq(r, Request{})
	}
	end()
}

func TestDBStatsConcurrent(t *testing.T) {
	is := is.New(t)
	_, s := WithDBStats(t.Context())
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			q := s.StartQuery()
			s.StartAcquire()()
			q()
		})
	}
	wg.Wait()
	var r Request
	s.Apply(&r)
	is.Eq(r.DBStats.Queries, 100)
	is.Eq(r.DBStats.Acquires, 100)
	is.True(r.Elapsed.QueryOnly+r.Elapsed.QueryAndWait <= r.DB)
	is.True(r.Elapsed.WaitOnly+r.Elapsed.QueryAndWait <= r.Acquire)
}

func TestDBStatsWire(t *testing.T) {
	is := is.New(t)
	srv := newPerfServer(t)
	initPerf(t, srv)
	r := Request{DBTimed: true, DBStats: &DBMetrics{}, Status: 200}
	RecordRequest(r)
	r.DBStats.Queries = 1
	r.DBStats.PeakQueries = 1
	r.DBStats.LongestQuery = 1500 * time.Microsecond
	r.DB = r.DBStats.LongestQuery
	RecordRequest(r)
	r.DBStats.Queries = 99
	RecordRequest(Request{Status: 200})
	Flush(time.Second)
	var records []map[string]any
	for _, p := range srv.received() {
		records = append(records, p.records...)
	}
	is.Eq(records[0]["db_stats"], map[string]any{"queries": 0., "acquires": 0., "peak_queries": 0., "peak_waits": 0., "longest_query_ms": 0.})
	is.Eq(records[1]["db_stats"], map[string]any{"queries": 1., "acquires": 0., "peak_queries": 1., "peak_waits": 0., "longest_query_ms": 1.5})
	_, ok := records[2]["db_stats"]
	is.True(!ok)
}

func BenchmarkDBStats(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_, s := WithDBStats(b.Context())
		s.StartAcquire()()
		s.StartQuery()()
		s.Apply(&Request{})
	}
}
