# prometheus-virtfusion-exporter

Prometheus exporter for VirtFusion panels.

## Commands

- `make check`: full gate (lint, `go mod tidy -diff`, `go test -race ./...`). Run before finishing.
- `make lint`: golangci-lint v2.16.0 with `.golangci.yml`. Format problems are lint findings.
- `make fmt`: fix formatting (gofumpt, goimports).
- One package: `golangci-lint run ./internal/collect` and `go test -race ./internal/collect`
- `make hooks`: enable the pre-push lint hook (once per clone).

Tests use `httptest` servers and need no panel or token. Do not run `make docker-push`.

## Layout

- No generated Go code.
- Metric names and labels are defined in `internal/metrics/desc.go` and listed in the README.
  Renaming or removing one breaks users' dashboards and alerts: add, do not rename.

## Rules

- Never silence a check (nolint, eslint-disable, noqa, type: ignore, `as any`, rubocop:disable) to get
  green. Fix the cause. A suppression needs the specific rule name and a reason, for example
  `//nolint:gosec // G402: opt-in --insecure-skip-tls flag for panels with self-signed certificates`.
