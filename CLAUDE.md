# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

co-proxy is a multi-protocol proxy server written in Go that acts as middleware to forward connections through various backend services (SOCKS5, SSH, or direct). It provides:
- Proxy server supporting SOCKS5, SOCKS4a, and HTTP/HTTPS protocols
- Admin web UI and REST API for user management
- User authentication with flexible backend routing
- Exit IP monitoring across multiple geolocation APIs

## Common Commands

```bash
# Build
go build -o co-proxy

# Run
./co-proxy

# Run tests
go test -v ./...

# Run a specific test
go test -run TestName -v ./...

# Format code
go fmt ./...
```

## Architecture

### Main Components

1. **Proxy Server** (`main.go:459-476`) - Listens on configured port, auto-detects protocol (SOCKS5/SOCKS4a/HTTP) from first byte

2. **Protocol Handlers**
   - SOCKS5 (`main.go:500-533`) - Username/password auth, CONNECT command
   - SOCKS4a (`main.go:622-670`) - Legacy SOCKS4 with domain support
   - HTTP (`main.go:672-747`) - HTTP/HTTPS proxying with CONNECT tunneling

3. **Admin HTTP API** (`main.go:275-457`) - REST endpoints for user management, exit IP monitoring, and static web UI (embedded via `//go:embed`)

4. **Backend System** (`backend.go`)
   - `direct` - Direct connection via base SOCKS5
   - `socks5` - Chain to another SOCKS5 server
   - `ssh` - SSH tunnel with password auth

5. **Exit IP Monitor** (`main.go:72-230`) - Periodically fetches public IP from multiple APIs with fallback support

### Data Flow

```
Client → Protocol Detection → Read Credentials → Authorize → Get Backend Dialer → Forward Traffic
                                                      ↓
                                        Base SOCKS5 Gateway → User's Backend → Target
```

### Key Patterns

- Backend registry with builder functions implementing `proxy.Dialer` interface
- Goroutine-per-connection model
- Bidirectional `io.Copy` for data forwarding
- Defer-based resource cleanup

## Configuration

Config file: `config.yaml`

Key settings:
- `listen` - Proxy server address (default `:1080`)
- `admin_listen` - Admin API address (default `127.0.0.1:8080`)
- `database.path` - SQLite database path (default `./data/proxy.db`)
- `gfw_socks5` - Base SOCKS5 gateway configuration
- `exit_ip.interval` - IP check interval
- `enabled_countries` - Geolocation options for users

## Testing

Tests use Go's built-in `testing` package with helpers:
- `newTestApp()` - Creates test app with in-memory SQLite
- `stubDialer` - Mock network connections
- `stubRoundTripper` - Mock HTTP responses
- Mock `net.Conn` with `net.Pipe()`

## API Endpoints

Served on `admin_listen`:
- `GET/POST /api/users` - List/create users
- `GET/PUT/DELETE /api/users/{username}` - User CRUD
- `GET /api/exit-ip` - Current exit IP status
- `GET /api/countries` - Enabled countries list
- `GET /openapi.json` - OpenAPI 3.0.0 spec
