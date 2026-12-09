# Contributing to BaseWire CNI

Thank you for your interest in contributing to **BaseWire CNI** (`github.com/seguler/basewire-cni`).

## Prerequisites

- Go (matching the version declared in `go.mod`)
- `make` (Linux/macOS/WSL) or PowerShell (Windows)
- `git`

## Building & Testing Locally

BaseWire uses zero external runtime services for unit tests and cross-compiles cleanly to static Linux binaries from Linux, macOS, and Windows.

### Vet & Unit Tests

```bash
go vet ./...
go test -count=1 ./...
```

On Linux/macOS (with CGO available for the race detector):

```bash
go test -race -count=1 ./...
```

You can also run the simulated 1,000-node peer reconciliation and `NetworkPolicy` scale benchmarks locally:

```bash
go test -bench=. -benchmem ./pkg/agent ./pkg/netpol
```

### Static Cross-Compilation (`linux/amd64` and `linux/arm64`)

On Linux / macOS / WSL:

```bash
make vet test build-linux-amd64 build-linux-arm64
```

Or cross-compile directly with Go (works on any OS):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/linux-amd64/basewire ./cmd/basewire
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/linux-amd64/basewire-agent ./cmd/basewire-agent

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/linux-arm64/basewire ./cmd/basewire
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/linux-arm64/basewire-agent ./cmd/basewire-agent
```

On Windows PowerShell (runs tests + `linux/amd64` static builds):

```powershell
.\scripts\build.ps1
```

## Submitting Pull Requests

1. Fork `https://github.com/seguler/basewire-cni` and create a feature branch from `main`.
2. Keep changes focused, minimal, and consistent with the existing architecture (avoid adding unnecessary third-party dependencies or runtime daemon RPCs on the `CNI ADD` hot path).
3. Add or update unit tests covering any new behavior or bug fix.
4. Ensure `go vet ./...`, `go test -count=1 ./...`, and both `linux/amd64` and `linux/arm64` static builds pass cleanly (check cross-platform `go vet` with `GOOS=linux GOARCH=amd64` and `GOOS=linux GOARCH=arm64`).
5. Never commit credentials, kubeconfigs, subscription IDs, SAS tokens, or real cluster public IPs — use RFC 5737 placeholders (`203.0.113.0/24`) in documentation.
6. Open a pull request against `main` with a concise summary of the change and how it was tested.
