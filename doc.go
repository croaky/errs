// Package errs provides an error reporting client for Go.
//
// The package exports a small surface: Init and Flush at startup
// and shutdown, CaptureException and CaptureMessage at call sites,
// and Wrap, Errorf, and PanicError to attach stack traces to errors.
//
// Events are queued on a bounded channel and sent to sockeye over HTTP
// with retries and backoff, or to an explicitly chosen journal writer. The client includes sampling by error and
// a circuit breaker.
//
// RecordRequest sends served requests to sockeye's perf page through a
// sender of its own, with its own bounded queue and circuit breaker. It
// posts to /perf/<repo>/<service> on the DSN's host. A journal-only client
// sends no request metrics. A request can carry a user id and extra
// properties. WithDBStats measures concurrent queries and pool waits
// in one request. RecordPool adds pool samples to sender diagnostics.
// The sender reports drops separately from request records. A missing
// reply does not prove that the server lost a record.
package errs
