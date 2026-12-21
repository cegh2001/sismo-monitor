---
trigger: glob
description: Go development guardrails
globs:
  - "**/*.go"
  - "go.mod"
  - "go.sum"
---

# Go Development Guardrails

## Code

- Prefer small, explicit functions and avoid unnecessary layers, interfaces, and abstractions.
- Define small interfaces in the consumer package and return concrete types unless abstraction is justified.
- Prefer the Go standard library over frameworks and ORMs.
- Propagate `context.Context` through I/O operations and keep cancellation deadlines explicit.
- Every goroutine must have a defined cancellation or completion path.
- Never discard errors with `_` or silent checks. Check resource cleanup and return or wrap errors.
- Wrap internal errors with operation context and `%w`.
- Check pointers and other fallible values before dereferencing.
- Do not mutate shared slices or maps concurrently; synchronize or isolate state ownership.
- Preserve existing behavior unless the request explicitly changes it.

## Testing

- Use table-driven tests and `t.Run`.
- Use `httptest` for HTTP handlers and clients.
- Cover happy paths, errors, `nil`, cancellation, and resource cleanup.
- Keep tests deterministic and isolated.

## Verification

- Run `go vet ./...`.
- Run `golangci-lint run`.
- Run `go test -race -v ./...`.
- Fix root causes; do not disable lint rules or add exclusions to hide findings.
