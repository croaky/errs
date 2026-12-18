package errs

import (
	"encoding/json/v2"
	"regexp"
	"strings"
	"time"
)

// PoolSample describes one pool. Use cumulative counters or nil for unknown values.
type PoolSample struct {
	Name             string `json:"name"`
	Busy             int    `json:"busy"`
	Idle             int    `json:"idle"`
	Max              int    `json:"max"`
	NewConnections   *int64 `json:"new_connections,omitempty"`
	EmptyAcquires    *int64 `json:"empty_acquires,omitempty"`
	CanceledAcquires *int64 `json:"canceled_acquires,omitempty"`
	Dials            *int64 `json:"dials,omitempty"`
	DialMicros       *int64 `json:"dial_micros,omitempty"`
}

var poolName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

type timedPool struct {
	PoolSample
	at time.Time
}

// RecordPool saves the latest sample for each of up to eight pools per batch.
// Use a fixed name that matches [a-z][a-z0-9_-]{0,31}.
func RecordPool(p PoolSample) {
	c := active.Load()
	if c == nil || c.journal != nil || len(p.Name) > 32 || !poolName.MatchString(p.Name) || p.Busy < 0 || p.Idle < 0 || p.Max < 0 {
		return
	}
	for _, counter := range []**int64{&p.NewConnections, &p.EmptyAcquires, &p.CanceledAcquires, &p.Dials, &p.DialMicros} {
		if *counter != nil {
			if **counter < 0 {
				return
			}
			*counter = new(**counter)
		}
	}
	p.Name = strings.Clone(p.Name)
	s := c.perfSender()
	if s == nil {
		return
	}
	sample := timedPool{p, c.now()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for i := range s.pools {
		if s.pools[i].Name == p.Name {
			s.pools[i] = sample
			return
		}
	}
	if len(s.pools) < 8 {
		s.pools = append(s.pools, sample)
	}
}

var perfProcess = newEventID()

type perfDrops struct {
	QueueFull   int64 `json:"queue_full"`
	InvalidTime int64 `json:"invalid_time"`
	Breaker     int64 `json:"breaker"`
	Delivery    int64 `json:"delivery"`
	Shutdown    int64 `json:"shutdown"`
}

func (d perfDrops) total() int64 {
	return d.QueueFull + d.InvalidTime + d.Breaker + d.Delivery + d.Shutdown
}

type perfDiagnostics struct {
	Process    string       `json:"process"`
	At         time.Time    `json:"at"`
	Pools      []PoolSample `json:"pools"`
	QueueDepth int          `json:"queue_depth"`
	OldestMs   float64      `json:"oldest_ms"`
	SendMs     float64      `json:"send_ms"`
	Drops      perfDrops    `json:"drops"`
}

// diagnostics takes the latest pool samples once. A retry uses the same header.
func (s *perfSender) diagnostics(now, oldest time.Time) perfDiagnostics {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := perfDiagnostics{
		Process: perfProcess, At: now.UTC(), QueueDepth: len(s.queue),
		OldestMs: ms(now.Sub(oldest)), SendMs: ms(s.lastSend), Drops: s.unsent,
	}
	for _, p := range s.pools {
		if now.Sub(p.at) < time.Minute {
			d.Pools = append(d.Pools, p.PoolSample)
		}
	}
	s.pools = nil
	return d
}

func (d perfDiagnostics) header() string {
	b, err := json.Marshal(d)
	if err != nil || len(b) > 4096 {
		return ""
	}
	return string(b)
}

// finish counts records still in the queue or awaiting a reply at timeout.
// The server can have accepted a POST even if its reply did not arrive.
func (s *perfSender) finish() {
	s.mu.Lock()
	s.cancel()
	s.unsent.Shutdown += s.pending
	s.dropped.Add(s.pending)
	s.pending = 0
	d := s.unsent
	s.mu.Unlock()
	if d.total() > 0 {
		logger.Printf("errs perf: unreported drops: queue_full=%d invalid_time=%d breaker=%d delivery=%d shutdown=%d; delivery and shutdown can include lost replies",
			d.QueueFull, d.InvalidTime, d.Breaker, d.Delivery, d.Shutdown)
	}
}
