package errs

import (
	"runtime"
	"strings"
	"testing"

	"github.com/croaky/is"
)

func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	for range 10 {
		f()
	}
	runtime.ReadMemStats(&b)
	return (b.TotalAlloc - a.TotalAlloc) / 10
}

type link struct{ Next *link }

func TestPerfExtraBoundsWork(t *testing.T) {
	const n = 8 << 20
	var chain *link
	for range 5000 {
		chain = &link{chain}
	}
	for name, v := range map[string]any{
		"text":    strings.Repeat("a", n),
		"control": strings.Repeat("\x01", n),
		"bytes":   make([]byte, n),
		"array":   make([]int, n),
		"nested":  []any{map[string]any{"q": strings.Repeat("a", n)}},
		"key":     map[string]int{strings.Repeat("a", n): 1},
		"field": struct {
			Q string `json:"q,omitempty"`
		}{strings.Repeat("a", n)},
		"chain": chain,
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			extra := map[string]any{"v": v}
			var out string
			got := allocated(func() { out = string(perfExtra(extra)) })
			is.True(out == perfExtraTruncated)
			is.True(got < 1<<20)
		})
	}
}

func TestPerfExtraKeepsValuesAtLimit(t *testing.T) {
	is := is.New(t)
	s := strings.Repeat("a", perfExtraMax-len(`{"v":""}`))
	is.True(string(perfExtra(map[string]any{"v": s})) == `{"v":"`+s+`"}`)
	is.True(string(perfExtra(map[string]any{"v": &s})) == `{"v":"`+s+`"}`)
	is.True(string(perfExtra(map[string]any{"v": s + "a"})) == perfExtraTruncated)
}

type shortText string

func (shortText) MarshalText() ([]byte, error) { return []byte("short"), nil }

func TestPerfExtraKeepsShortMarshalOfLongValue(t *testing.T) {
	is := is.New(t)
	v := shortText(strings.Repeat("a", 2*perfExtraMax))
	is.True(string(perfExtra(map[string]any{"v": v})) == `{"v":"short"}`)
}

type countingText struct{ n *int }

func (c countingText) MarshalText() ([]byte, error) { *c.n++; return []byte("x"), nil }

func TestRecordRequestAfterFlushDoesNotEncode(t *testing.T) {
	is := is.New(t)
	s := &perfSender{c: &client{}, queue: make(chan perfRecord, 1)}
	s.close()
	n := 0
	s.add(Request{Extra: map[string]any{"v": countingText{&n}}})
	is.True(n == 0)
}
