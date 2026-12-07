package errs

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var stackErrType = reflect.TypeFor[*stackErr]()

// event represents an error or message event payload.
type event struct {
	EventID     string            `json:"event_id"`
	Timestamp   string            `json:"timestamp"`
	Platform    string            `json:"platform"`
	Level       string            `json:"level"`
	Environment string            `json:"environment,omitempty"`
	Release     string            `json:"release,omitempty"`
	ServerName  string            `json:"server_name,omitempty"`
	SDK         sdkInfo           `json:"sdk"`
	Tags        map[string]string `json:"tags,omitempty"`
	Extra       map[string]string `json:"extra,omitempty"`
	Fingerprint []string          `json:"fingerprint,omitempty"`
	Message     string            `json:"message,omitempty"`
	Count       int               `json:"count,omitzero"`
	Stacktrace  *stacktrace       `json:"stacktrace,omitempty"`
	Exception   *exceptionPayload `json:"exception,omitempty"`
}

// The limits on the caller text in one event. With the message and
// exception limits and a 64-frame stack, they keep an encoded event
// under about 200 KiB. The fingerprint limits also bound the sampling
// key of fingerprintKey.
const (
	maxTags             = 50
	maxExtras           = 50
	maxFingerprintParts = 10
	maxKeyBytes         = 64
	maxTagBytes         = 1 << 10
	maxExtraBytes       = 2 << 10
	maxFingerprintBytes = 256
	maxLevelBytes       = 16
	maxStackFrames      = 64
)

type sdkInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type exceptionPayload struct {
	Values []exceptionValue `json:"values"`
}

type exceptionValue struct {
	Type       string      `json:"type"`
	Value      string      `json:"value"`
	Stacktrace *stacktrace `json:"stacktrace,omitempty"`
}

type stacktrace struct {
	Frames []frame `json:"frames"`
}

type frame struct {
	AbsPath  string `json:"abs_path,omitempty"`
	Filename string `json:"filename,omitempty"`
	Function string `json:"function,omitempty"`
	Lineno   int    `json:"lineno"`
	InApp    bool   `json:"in_app"`
}

// newEvent constructs a base event with default fields populated.
func (c *client) newEvent(level string, opts []Option) *event {
	now := c.now()
	e := &event{
		EventID:     newEventID(),
		Timestamp:   now.UTC().Format(time.RFC3339),
		Platform:    "go",
		Level:       level,
		Environment: c.environment,
		Release:     c.release,
		ServerName:  c.serverName,
		SDK:         sdkInfo{Name: sdkName, Version: sdkVersion},
	}
	for _, o := range opts {
		o(e)
	}
	return e
}

// truncate trims string s to maxMessageBytes bytes at a rune boundary.
func truncate(s string) string { return cut(s, maxMessageBytes) }

// cut trims s so its JSON-encoded string content stays within n bytes
// at a rune boundary. It returns a copy, also of a short s, so the
// result does not keep a longer string in memory. A short s can be a
// substring of a long string, such as r.Method of the request line.
func cut(s string, n int) string {
	encoded := 0
	for i := 0; i < len(s); {
		var step, enc int
		if b := s[i]; b < utf8.RuneSelf {
			step = 1
			switch {
			case b < 0x20:
				switch b {
				case '\b', '\f', '\n', '\r', '\t':
					enc = 2
				default:
					enc = 6
				}
			case b == '"' || b == '\\':
				enc = 2
			default:
				enc = 1
			}
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			step = size
			if r == utf8.RuneError && size == 1 {
				enc = 3
			} else {
				enc = size
			}
		}
		if encoded+enc > n {
			return strings.Clone(s[:i])
		}
		encoded += enc
		i += step
	}
	return strings.Clone(s)
}

// eventKey makes a tag or extra key canonical. It cuts the key to
// maxKeyBytes, replaces each run of invalid UTF-8 with U+FFFD, and cuts
// again, because a replacement is longer than the byte it replaces.
// The wire encoder also replaces invalid bytes, but it refuses two map
// keys that become one JSON name. After eventKey, the event holds one
// entry for them. The first cut bounds the work for a long key.
func eventKey(s string) string {
	k := cut(s, maxKeyBytes)
	if utf8.ValidString(k) {
		return k
	}
	return cut(strings.ToValidUTF8(k, "\uFFFD"), maxKeyBytes)
}

const panickedErrorText = "error panicked in Error()"

func safeErrorText(err error) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text = panickedErrorText
			ok = false
		}
	}()
	return err.Error(), true
}

// exceptionFromError builds an exception payload for err.
func exceptionFromError(err error, fallbackPCs []uintptr, root, inAppPrefix string) *exceptionPayload {
	pcs := stackFromError(err)
	if pcs == nil {
		pcs = fallbackPCs
	}
	text, _ := safeErrorText(err)
	val := exceptionValue{
		Type:  errorTypeName(err),
		Value: truncate(text),
	}
	if frames := resolveFrames(pcs, root, inAppPrefix); len(frames) > 0 {
		val.Stacktrace = &stacktrace{Frames: frames}
	}
	return &exceptionPayload{Values: []exceptionValue{val}}
}

var plainErrorType = reflect.TypeOf(errors.New(""))

const maxTitleBytes = 40

// errorTypeName returns the type name used for issue grouping.
func errorTypeName(err error) string {
	t := baseErrorType(err)
	if t == nil {
		return "error"
	}
	if t == plainErrorType {
		if text, ok := safeErrorText(err); ok {
			if title := titleFromMessage(text); title != "" {
				return title
			}
		}
	}
	return t.String()
}

// titleFromMessage extracts the leading error phrase before the first ": ".
// It returns a copy, so the title does not keep msg in memory.
func titleFromMessage(msg string) string {
	title, _, _ := strings.Cut(msg, ": ")
	title = strings.TrimSpace(title)
	if title == "" || len(title) > maxTitleBytes {
		return ""
	}
	if strings.ContainsFunc(title, notLabelRune) {
		return ""
	}
	return strings.Clone(title)
}

func notLabelRune(r rune) bool {
	return unicode.IsDigit(r) || !unicode.IsPrint(r)
}

func baseErrorType(err error) reflect.Type {
	for e := err; e != nil; {
		t := reflect.TypeOf(e)
		if t != nil && !isWrapperType(t) {
			return t
		}
		switch u := e.(type) {
		case interface{ Unwrap() error }:
			e = safeUnwrapSingle(u)
		case interface{ Unwrap() []error }:
			for _, c := range safeUnwrapMulti(u) {
				if t := baseErrorType(c); t != nil {
					return t
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

func isWrapperType(t reflect.Type) bool {
	if t == stackErrType {
		return true
	}
	base := t
	if base.Kind() == reflect.Pointer {
		base = base.Elem()
	}
	// Compare the package and the name apart, so no string is built.
	switch base.PkgPath() {
	case "fmt":
		name := base.Name()
		return name == "wrapError" || name == "wrapErrors"
	case "errors":
		return base.Name() == "joinError"
	default:
		return false
	}
}

// resolveFrames converts program counters into a slice of stack frames.
// It resolves at most maxStackFrames innermost program counters and
// keeps at most maxStackFrames frames, whatever the stack's source.
func resolveFrames(pcs []uintptr, root, inAppPrefix string) []frame {
	if len(pcs) == 0 {
		return nil
	}
	if len(pcs) > maxStackFrames {
		pcs = pcs[:maxStackFrames]
	}
	out := make([]frame, 0, len(pcs))
	cf := runtime.CallersFrames(pcs)
	for {
		f, more := cf.Next()
		if f.Function != "" && !strings.HasPrefix(f.Function, "runtime.") {
			out = append(out, frame{
				AbsPath:  f.File,
				Filename: relativeTo(f.File, root),
				Function: f.Function,
				Lineno:   f.Line,
				InApp:    inApp(f.Function, inAppPrefix),
			})
			if len(out) == maxStackFrames {
				break
			}
		}
		if !more {
			break
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// inApp reports whether the function belongs to the application:
// package main (main.*), a package under prefix, or the module root
// whose final path segment contains dots escaped as %2e by the Go
// runtime. resolveFrames calls it for each frame, so it builds no
// string.
func inApp(fn, prefix string) bool {
	if strings.HasPrefix(fn, "main.") {
		return true
	}
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return false
	}
	if len(fn) > len(prefix) && strings.HasPrefix(fn, prefix) {
		c := fn[len(prefix)]
		if c == '/' || c == '.' {
			return true
		}
	}
	slash := strings.LastIndexByte(prefix, '/')
	head, tail := prefix[:slash+1], prefix[slash+1:]
	if strings.IndexByte(tail, '.') >= 0 {
		return hasEscapedDotPrefix(fn, head, tail)
	}
	return false
}

func hasEscapedDotPrefix(fn, head, tail string) bool {
	if !strings.HasPrefix(fn, head) {
		return false
	}
	s := fn[len(head):]
	for i := 0; i < len(tail); i++ {
		if tail[i] == '.' {
			if !strings.HasPrefix(s, "%2e") {
				return false
			}
			s = s[3:]
			continue
		}
		if len(s) == 0 || s[0] != tail[i] {
			return false
		}
		s = s[1:]
	}
	return len(s) > 0 && s[0] == '.'
}

// relativeTo trims root and "/" from the file path when path starts
// with them. resolveFrames calls it for each frame, so it builds no
// string.
func relativeTo(path, root string) string {
	if root == "" || len(path) <= len(root) || !strings.HasPrefix(path, root) || path[len(root)] != '/' {
		return path
	}
	return path[len(root)+1:]
}
