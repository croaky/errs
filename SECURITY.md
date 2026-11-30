# Security

Tier: single-user local tool and rendering library (Go error and perf
reporting client).

`errs` is a Go standard-library client that captures application errors
and HTTP request performance records and sends them to a configured
sockeye server over HTTPS or writes structured error lines to a log
writer.

## Assets

1. The sockeye DSN credential configured in `Init`.
2. Availability and bounded memory of the host application calling
   `CaptureException`, `CaptureMessage`, or `RecordRequest`.

## Adversaries

1. Untrusted user or network input inside error messages, request paths,
   or extra fields attempting to exhaust memory or CPU during capture
   and JSON encoding, or inject control text into diagnostics.
2. Diagnostic errors that accidentally leak the configured DSN or
   credentials into logs.
3. A compromised dependency in `tools.mod`.

## Accepted risks

Resolve scanner findings in these areas as `accepted_risk` instead of
adding defensive code:

- **Caller-chosen DSN and transport**: The calling application supplies
  the DSN and optional HTTP transport. `errs` does not enforce a
  hardcoded server allowlist.
- **Best-effort delivery**: `errs` drops events when its bounded queue
  is full or the circuit breaker opens, so reporting never blocks or
  exhausts the host process.
- **Caller process compromise**: An attacker who controls the calling
  Go process already holds its memory and credentials.
