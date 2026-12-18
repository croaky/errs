package errs

import (
	"context"
	"sync"
	"time"
)

// DBMetrics describes database work in one request.
type DBMetrics struct {
	Queries, Acquires      int
	PeakQueries, PeakWaits int
	LongestQuery           time.Duration
}

// DBStats measures concurrent queries and pool waits for one request.
type DBStats struct {
	mu                sync.Mutex
	last              time.Time
	queries, waits    int
	db, acquire       time.Duration
	elapsed           DBElapsed
	metrics           DBMetrics
	incomplete, final bool
}

type dbKey struct{}

// WithDBStats starts a new measurement. Pass the context to each database call.
func WithDBStats(ctx context.Context) (context.Context, *DBStats) {
	s := &DBStats{}
	return context.WithValue(ctx, dbKey{}, s), s
}

// DBStatsFrom returns nil when ctx has no measurement.
func DBStatsFrom(ctx context.Context) *DBStats {
	s, _ := ctx.Value(dbKey{}).(*DBStats)
	return s
}

// StartQuery returns a function that ends the query. A nil receiver does nothing.
func (s *DBStats) StartQuery() func() { return s.start(true) }

// StartAcquire returns a function that ends the wait. A nil receiver does nothing.
func (s *DBStats) StartAcquire() func() { return s.start(false) }

// advance charges each interval to exactly one state under the lock.
func (s *DBStats) advance() time.Time {
	at := time.Now()
	d := at.Sub(s.last)
	s.last = at
	switch {
	case s.queries > 0 && s.waits > 0:
		s.elapsed.QueryAndWait += d
	case s.queries > 0:
		s.elapsed.QueryOnly += d
	case s.waits > 0:
		s.elapsed.WaitOnly += d
	}
	return at
}

func (s *DBStats) start(query bool) func() {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.final || s.incomplete {
		return func() {}
	}
	start := s.advance()
	if query {
		s.queries++
		s.metrics.Queries++
		s.metrics.PeakQueries = max(s.queries, s.metrics.PeakQueries)
	} else {
		s.waits++
		s.metrics.Acquires++
		s.metrics.PeakWaits = max(s.waits, s.metrics.PeakWaits)
	}
	ended := false
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ended || s.final {
			return
		}
		ended = true
		d := s.advance().Sub(start)
		if query {
			s.queries--
			s.db += d
			s.metrics.LongestQuery = max(d, s.metrics.LongestQuery)
		} else {
			s.waits--
			s.acquire += d
		}
	}
}

// Incomplete suppresses timing when the driver cannot measure all the work.
func (s *DBStats) Incomplete() {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.final {
			s.incomplete = true
		}
	}
}

// Apply ends the measurement. It omits timing if any operation is still active.
func (s *DBStats) Apply(r *Request) {
	r.DBTimed, r.DB, r.Acquire, r.Elapsed, r.DBStats = false, 0, 0, nil, nil
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.final = true
	if s.incomplete || s.queries != 0 || s.waits != 0 {
		return
	}
	elapsed, metrics := s.elapsed, s.metrics
	r.DBTimed, r.DB, r.Acquire, r.Elapsed, r.DBStats = true, s.db, s.acquire, &elapsed, &metrics
}
