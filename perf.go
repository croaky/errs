package errs

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Request is one HTTP request a service served. RecordRequest sends it
// to sockeye's perf page.
type Request struct {
	// Route names the page, with no query string and no ids:
	// "/companies/show", not "/companies/show?id=42". RecordRequest
	// removes a query string in all cases. It sends a route past 256
	// bytes as "/{long}", the label sockeye gives such a route.
	Route string
	// Pattern is the matched http.Request.Pattern, when the router supplies it.
	// It stays exact, including method, host and wildcard names.
	// RecordRequest cuts a pattern past 256 bytes.
	Pattern string
	Status  int
	// Duration is the whole request. DB is the time its queries took,
	// and Acquire the time they waited for a pool connection.
	Duration time.Duration
	DB       time.Duration
	Acquire  time.Duration
	// DBTimed says the service measured DB and Acquire, so a zero is a
	// request with no database time. When it is false, RecordRequest
	// sends neither, and sockeye shows the request as untimed rather
	// than as zero database work.
	DBTimed bool
	// Elapsed is the request's wall time split by what ran: only
	// queries, only pool waits, or both at once. The rest is time in
	// which neither ran. nil sends no split, and sockeye shows none.
	Elapsed *DBElapsed
	// DBStats holds query and acquisition measurements for this request.
	DBStats *DBMetrics
	// Time is when the request happened. Zero means now. RecordRequest
	// drops a record whose Time is older than 55 minutes or whose year
	// is outside 0..9999 so one record does not fail its batch.
	Time time.Time
	// User is the service's id for the signed-in user. sockeye counts
	// the user's requests for each route and day, and stores no other
	// fact about the user. Send an id, not a name or an email address.
	// RecordRequest cuts a user past 64 bytes, and sends none that
	// holds a control character.
	User string
	// Method is the HTTP method. RecordRequest sends it in uppercase,
	// and sends none past 16 letters.
	Method string
	// Extra holds properties of a request the service chose to
	// inspect, such as a search's filters or an MCP tool's name and
	// arguments. sockeye keeps a row for each record that has it. Keys
	// must match [a-z0-9_] and be at most 64 bytes, and the JSON must
	// be at most 2 KiB. RecordRequest replaces an Extra that breaks a
	// limit with a note that says which, so one record does not fail
	// its batch. Do not put a token, a password, a cookie, or a mail
	// body in it.
	Extra map[string]any
}

type perfDBMetrics struct {
	Queries        int     `json:"queries"`
	Acquires       int     `json:"acquires"`
	PeakQueries    int     `json:"peak_queries"`
	PeakWaits      int     `json:"peak_waits"`
	LongestQueryMs float64 `json:"longest_query_ms"`
}

const (
	perfRouteMax   = 256 // sockeye's limit; it labels a longer route perfRouteLong
	perfRouteLong  = "/{long}"
	perfPatternMax = 256
	perfUserMax    = 64
	perfMethodMax  = 16
	perfExtraMax   = 2 << 10 // 2 KiB, sockeye's limit

	perfExtraTruncated = `{"truncated":"extra passed the limit of 2048 bytes"}`
)

var errExtraTooBig = errors.New("extra passed the limit")

// perfExtraKey reports whether k has the form sockeye takes for an
// Extra key: 1 to 64 bytes of [a-z0-9_]. It is the regexp
// ^[a-z0-9_]{1,64}$ as a byte loop, since RecordRequest checks each
// key of each record.
func perfExtraKey(k string) bool {
	if len(k) == 0 || len(k) > 64 {
		return false
	}
	for i := 0; i < len(k); i++ {
		if c := k[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// DBElapsed is a request's wall time in which only queries ran, only
// pool waits ran, or both ran at once. The three never overlap, so
// their sum is at most the request's Duration. DB and Acquire add up
// work, and can be more than Duration when queries run at the same
// time; these do not.
type DBElapsed struct {
	QueryOnly    time.Duration
	WaitOnly     time.Duration
	QueryAndWait time.Duration
}

const (
	// perfQueue is how many records wait to send. RecordRequest drops
	// a record past it, and counts it.
	perfQueue = 5000
	// perfBatchMax is the most records sockeye takes in one POST.
	perfBatchMax = 50
	// perfTries is how many times the sender sends one batch.
	perfTries = 3
	// perfMaxAge is how old a batch's oldest record may be at a retry.
	// sockeye refuses records older than one hour.
	perfMaxAge = 55 * time.Minute
)

// perfEvery is how often the sender posts what it has, and an empty
// batch when it has nothing, so sockeye reads a quiet minute as quiet
// and not as missing.
var perfEvery = 10 * time.Second

// perfRecord is one request as sockeye's POST /perf reads it.
type perfRecord struct {
	Route       string         `json:"route"`
	Pattern     string         `json:"pattern,omitempty"`
	Status      int            `json:"status"`
	DurationMs  float64        `json:"duration_ms"`
	DBMs        *float64       `json:"db_ms,omitempty"`
	AcquireMs   *float64       `json:"acquire_ms,omitempty"`
	DBStats     *perfDBMetrics `json:"db_stats,omitempty"`
	QueryOnlyMs *float64       `json:"query_only_ms,omitempty"`
	WaitOnlyMs  *float64       `json:"wait_only_ms,omitempty"`
	QueryWaitMs *float64       `json:"query_wait_ms,omitempty"`
	Time        time.Time      `json:"time"`
	User        string         `json:"user,omitempty"`
	Method      string         `json:"method,omitempty"`
	Extra       jsontext.Value `json:"extra,omitzero"`
}

// perfRoute returns the route as sockeye takes it: with no query
// string, "/" when empty, and perfRouteLong when past perfRouteMax
// bytes. It returns a copy or a constant, so a queued record does not
// hold the caller's string. A short r.URL.Path shares the memory of
// the whole request line.
func perfRoute(route string) string {
	i := strings.IndexByte(route, '?')
	if i < 0 {
		i = len(route)
	}
	switch {
	case i == 0:
		return "/"
	case i > perfRouteMax:
		return perfRouteLong
	}
	return strings.Clone(route[:i])
}

// perfCut returns a copy of s cut to n bytes, with no split rune at
// the end. It copies a short s too, so a queued record does not hold
// the caller's larger string.
func perfCut(s string, n int) string {
	if len(s) <= n {
		return strings.Clone(s)
	}
	return strings.Clone(strings.ToValidUTF8(s[:n], ""))
}

// perfUser returns the user as sockeye takes it: cut to perfUserMax
// bytes, or "" when it holds a control character.
func perfUser(u string) string {
	if strings.ContainsAny(u, "\r\n\x00") {
		return ""
	}
	return perfCut(u, perfUserMax)
}

// perfMethod returns the method in uppercase, or "" when it is not
// one to sixteen letters. It returns a constant for a standard method
// and a copy for any other, so a queued record does not hold the
// caller's string. r.Method shares the memory of the whole request
// line.
func perfMethod(m string) string {
	m = strings.ToUpper(m)
	if len(m) > perfMethodMax || strings.ContainsFunc(m, func(c rune) bool { return c < 'A' || c > 'Z' }) {
		return ""
	}
	switch m {
	case http.MethodGet:
		return http.MethodGet
	case http.MethodPost:
		return http.MethodPost
	case http.MethodPut:
		return http.MethodPut
	case http.MethodPatch:
		return http.MethodPatch
	case http.MethodDelete:
		return http.MethodDelete
	case http.MethodHead:
		return http.MethodHead
	case http.MethodOptions:
		return http.MethodOptions
	}
	return strings.Clone(m)
}

// extraLimit holds the encode options that stop one Extra at the
// limit. The pool reuses them, since new marshalers cost allocations
// on each request.
type extraLimit struct {
	// budget is a lower bound of the bytes that remain under the limit.
	budget int
	opts   json.Options
}

var extraLimits = sync.Pool{New: func() any {
	l := &extraLimit{}
	// The hook sees each value before the encoder writes it.
	hook := json.MarshalToFunc(func(_ *jsontext.Encoder, v any) error {
		if l.budget -= minEncoded(v); l.budget < 0 {
			return errExtraTooBig
		}
		return errors.ErrUnsupported
	})
	l.opts = json.JoinOptions(wireJSON, json.WithMarshalers(json.JoinMarshalers(hook, wireDuration)))
	return l
}}

// perfExtra encodes extra as sockeye takes it. An extra that breaks a
// limit or panics while encoding becomes a note that says which, since
// sockeye refuses the whole batch for one bad record. Each note has a
// fixed size and holds no caller text, so a note never breaks the limit
// itself.
//
// It stops the encode at the first value that passes the limit, so a
// large value costs about the same as a small one. A marshal method of
// the host runs in full, since it is host code.
func perfExtra(extra map[string]any) (out jsontext.Value) {
	if extra == nil {
		return nil
	}
	for k := range extra {
		if !perfExtraKey(k) {
			return jsontext.Value(`{"invalid":"extra keys must match [a-z0-9_] and be at most 64 bytes"}`)
		}
	}
	defer func() {
		if recover() != nil {
			out = jsontext.Value(`{"invalid":"extra panicked while it encoded"}`)
		}
	}()
	l := extraLimits.Get().(*extraLimit)
	l.budget = perfExtraMax
	b, err := json.Marshal(extra, l.opts)
	budget := l.budget
	extraLimits.Put(l)
	switch {
	case budget < 0:
		return jsontext.Value(perfExtraTruncated)
	case err != nil:
		return jsontext.Value(`{"invalid":"extra does not encode as JSON"}`)
	case len(b) > perfExtraMax:
		return jsontext.Value(perfExtraTruncated)
	}
	return b
}

// minEncoded returns a lower bound of the bytes that v adds to a JSON
// document. v is a pointer to the value, as a marshal hook gets it. It
// returns 0 for a type with its own marshal method, since that method
// can write less than the value holds.
func minEncoded(v any) int {
	switch v.(type) {
	case json.Marshaler, json.MarshalerTo, encoding.TextMarshaler, encoding.TextAppender:
		return 0
	}
	switch e := reflect.ValueOf(v).Elem(); e.Kind() {
	case reflect.String, reflect.Slice, reflect.Array, reflect.Map:
		return e.Len()
	case reflect.Struct:
		return 1 // so a long chain of structs ends
	}
	return 0
}

// perfSender sends request records to sockeye. It shares the DSN with
// error delivery and nothing else: its own queue, goroutine, and
// circuit breaker, so a slow perf endpoint does not stop errors, and
// the reverse.
type perfSender struct {
	c        *client
	endpoint string

	mu         sync.Mutex
	closed     bool
	queue      chan perfRecord
	done       chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	pools      []timedPool
	pending    int64 // queued, in the batch or waiting for a reply
	lastSend   time.Duration
	lastReport time.Time
	// stalled bounds the goroutines that post leaves on stalled
	// response bodies. post makes it on the first batch.
	stalled chan struct{}

	// dropped counts every record this process dropped. unsent counts
	// those dropped since sockeye last accepted a batch, which the next
	// batch reports in its Dropped-Records header.
	dropped atomic.Int64
	unsent  perfDrops

	breakerMu sync.Mutex
	failures  int
	openUntil time.Time
}

// RecordRequest queues one request for sockeye's perf page. It never
// blocks: a full queue drops the request and counts it. It does
// nothing for a journal-only client or when Init got no DSN. The first
// RecordRequest or RecordPool starts the sender.
func RecordRequest(r Request) {
	c := active.Load()
	if c == nil || c.journal != nil {
		return
	}
	if s := c.perfSender(); s != nil {
		s.add(r)
	}
}

// DroppedRequests returns how many request records this process
// dropped or could not confirm, including records pending at the Flush deadline.
func DroppedRequests() int64 {
	c := active.Load()
	if c == nil {
		return 0
	}
	if s := c.perf.Load(); s != nil {
		return s.dropped.Load()
	}
	return 0
}

// perfSender returns the client's sender, and starts it on first use.
// A client that Flush closed starts none.
func (c *client) perfSender() *perfSender {
	c.perfOnce.Do(func() {
		if c.closed.Load() {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		s := &perfSender{
			ctx:      ctx,
			cancel:   cancel,
			c:        c,
			endpoint: c.dsn.perfEndpoint,
			queue:    make(chan perfRecord, perfQueue),
			done:     make(chan struct{}),
		}
		c.perf.Store(s)
		go s.run()
	})
	return c.perf.Load()
}

// validPerfTime reports whether at encodes as RFC 3339 (years 0..9999)
// and is within perfMaxAge of now so sockeye does not refuse the whole
// batch for one stale or out-of-range record.
func validPerfTime(at, now time.Time) bool {
	y := at.Year()
	if y < 0 || y > 9999 {
		return false
	}
	return now.Sub(at) <= perfMaxAge
}

func (s *perfSender) add(r Request) {
	now := s.c.now()
	at := r.Time
	if at.IsZero() {
		at = now
	}
	at = at.UTC()
	if !validPerfTime(at, now) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closed {
			s.unsent.InvalidTime++
			s.dropped.Add(1)
		}
		return
	}
	// Skip the encode of a record that a closed sender discards. The
	// lock does not cover the encode, which runs host code.
	if s.isClosed() {
		return
	}
	rec := perfRecord{
		Route:      perfRoute(r.Route),
		Pattern:    perfCut(r.Pattern, perfPatternMax),
		Status:     r.Status,
		DurationMs: ms(r.Duration),
		Time:       at,
		User:       perfUser(r.User),
		Method:     perfMethod(r.Method),
		Extra:      perfExtra(r.Extra),
	}
	if r.DBTimed {
		db, acquire := ms(r.DB), ms(r.Acquire)
		rec.DBMs, rec.AcquireMs = &db, &acquire
	}
	if m := r.DBStats; m != nil {
		rec.DBStats = &perfDBMetrics{m.Queries, m.Acquires, m.PeakQueries, m.PeakWaits, ms(m.LongestQuery)}
	}
	if e := r.Elapsed; e != nil {
		q, w, b := ms(e.QueryOnly), ms(e.WaitOnly), ms(e.QueryAndWait)
		rec.QueryOnlyMs, rec.WaitOnlyMs, rec.QueryWaitMs = &q, &w, &b
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.queue <- rec:
		s.pending++
	default:
		s.unsent.QueueFull++
		s.dropped.Add(1)
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (s *perfSender) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// close stops the sender. run sends what is queued, and closes done.
func (s *perfSender) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.queue)
	}
}

// run posts a batch at perfBatchMax records, and every perfEvery
// whatever it has, an empty batch too.
func (s *perfSender) run() {
	defer close(s.done)
	t := time.NewTicker(perfEvery)
	defer t.Stop()
	batch := make([]perfRecord, 0, perfBatchMax)
	for {
		select {
		case <-s.ctx.Done():
			// Flush already closed the queue and counted these records.
			for range s.queue {
			}
			return
		case r, ok := <-s.queue:
			if !ok {
				s.mu.Lock()
				report := len(s.pools) > 0 || s.unsent.total() > 0
				s.mu.Unlock()
				if len(batch) > 0 || report {
					s.send(batch)
				}
				return
			}
			batch = append(batch, r)
			if len(batch) == perfBatchMax {
				batch = s.sendBatch(batch)
			}
		case <-t.C:
			batch = s.sendBatch(batch)
		}
	}
}

// sendBatch sends batch and returns it empty, for the next batch. It
// clears each record first, so the buffer does not keep the strings
// and the Extra of sent records in memory.
func (s *perfSender) sendBatch(batch []perfRecord) []perfRecord {
	s.send(batch)
	clear(batch)
	return batch[:0]
}

// send posts one batch. It encodes the body once, with its drop count,
// and every try sends the same bytes under the same Idempotency-Key,
// so sockeye counts the batch once whichever try it took. A 409 says
// another producer counts the service's requests, so the batch is
// discarded and not counted as dropped. Any other failure drops the
// batch, and the next batch reports its records with the drops before
// it.
func (s *perfSender) send(batch []perfRecord) {
	n := int64(len(batch))
	if !s.allow() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() == nil {
			s.pending -= n
			s.unsent.Breaker += n
			s.dropped.Add(n)
		}
		return
	}
	now := s.c.now()
	oldest := now
	for _, r := range batch {
		if r.Time.Before(oldest) {
			oldest = r.Time
		}
	}
	var d perfDiagnostics
	var header string
	status := 0
	if body, err := json.Marshal(batch, wireJSON); err == nil {
		d = s.diagnostics(now, oldest)
		if d.Drops.total() > 0 || len(d.Pools) > 0 || !s.lastReport.Equal(now.Truncate(time.Minute)) {
			header = d.header()
		}
		start := time.Now()
		status = s.post(body, newEventID(), d.Drops.total(), oldest, header)
		s.lastSend = time.Since(start)
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.pending -= n
	ok := status/100 == 2 || status == 409
	if status/100 == 2 {
		// Keep drops that occurred while the sender waited for a reply.
		s.unsent.QueueFull -= d.Drops.QueueFull
		s.unsent.InvalidTime -= d.Drops.InvalidTime
		s.unsent.Breaker -= d.Drops.Breaker
		s.unsent.Delivery -= d.Drops.Delivery
		if header != "" {
			s.lastReport = now.Truncate(time.Minute)
		}
	} else if !ok {
		s.unsent.Delivery += n
		s.dropped.Add(n)
	}
	s.mu.Unlock()
	s.record(ok)
}

// post sends body up to perfTries times and returns the last status,
// or 0 when no try got an answer. It retries a transport error and a
// transient status, after Retry-After when the server sends one, and
// stops when the oldest record nears the age sockeye refuses.
func (s *perfSender) post(body []byte, key string, unsent int64, oldest time.Time, header string) int {
	status := 0
	var wait time.Duration
	if s.stalled == nil {
		s.stalled = make(chan struct{}, maxStalled)
	}
	for i := range perfTries {
		if i > 0 {
			if wait > 0 {
				select {
				case <-s.ctx.Done():
					return 0
				case <-time.After(wait):
				}
			}
			if s.c.now().Sub(oldest) > perfMaxAge {
				break
			}
		}
		wait = retryDelays[min(i, len(retryDelays)-1)]
		req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
		if err != nil {
			logger.Printf("errs perf: build request: %s", sanitizeLogText(err.Error(), maxLogErrorBytes))
			return 0
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Authorization", "Bearer "+s.c.dsn.key)
		req.Header.Set("Idempotency-Key", key)
		if header != "" {
			req.Header.Set("Perf-Diagnostics", header)
		}
		if unsent > 0 {
			req.Header.Set("Dropped-Records", strconv.FormatInt(unsent, 10))
		}
		// Every batch from a client that captures usage says so, an
		// empty one too, so sockeye reads its minutes as covered.
		if s.c.captureUsage {
			req.Header.Set("Perf-Capture", "usage")
		}
		r, err := attempt(s.c.httpClient, s.stalled, req)
		if err != nil {
			if s.ctx.Err() != nil {
				return 0
			}
			status = 0
			if errors.Is(err, errStalled) {
				break
			}
			continue
		}
		status = r.status
		if !isTransient(status) {
			break
		}
		wait = max(wait, r.retryAfter)
	}
	if status/100 != 2 && status != 409 {
		logger.Printf("errs perf: send: HTTP %d after retries", status)
	}
	return status
}

// allow reports whether the breaker lets a batch through.
func (s *perfSender) allow() bool {
	s.breakerMu.Lock()
	defer s.breakerMu.Unlock()
	return !s.c.now().Before(s.openUntil)
}

// record counts a send result, on the schedule error delivery uses.
func (s *perfSender) record(ok bool) {
	s.breakerMu.Lock()
	defer s.breakerMu.Unlock()
	if ok {
		s.failures = 0
		return
	}
	s.failures++
	if s.failures >= breakerFailures {
		s.openUntil = s.c.now().Add(breakerPause(s.failures))
	}
}
