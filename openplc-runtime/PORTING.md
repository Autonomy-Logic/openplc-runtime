# Porting conventions

This module is the Go port of the runtime REST server (`webserver/` of this repository, started by
`start_openplc.sh` as `python3 -m webserver.app`). The Python code is the specification; read it, never edit it.
The C/C++ core (`core/`, `plc_main`), the Python plugins it embeds and the `bootloader/` module stay as they are.

## Fidelity

- Clients: the OpenPLC Editor (web and desktop), autonomy-node through the agent's `run_command`, the bootloader
  and HMI pages. They must not notice the change: same paths, methods, status codes, JSON field names, messages,
  Socket.IO events and side effects as the Python code.
- Same files: `.env`, `restapi.db` (SQLAlchemy schema, Werkzeug PBKDF2 hashes with the pepper), certificates,
  `plugins.conf`, `core/generated`, the stored project, retain and image files, VPP licences. A device must be able
  to switch between the Python and the Go server in either direction.
- Where the Python behaviour is unclear, read its tests under `tests/` (mostly `tests/pytest/`) and port the cases.
- Never invent behaviour. Anything you could not port goes in your final report with the reason.

## Layout

- `internal/auth`: `.env` secrets, accounts, sessions, tokens (flask_jwt_extended format). Owned by the accounts agent.
- `internal/httpx`: JSON replies, `Allow(store, logger, key, handler)` (access.allow), `Required`, `Authenticate`,
  `AccountOf(r)`, `Policy`, `May`, `CommandKey`, `Refuse`. Shared; do not edit it, report what you need.
- `internal/plc`: plc_main and EtherDOG supervision, command socket, log socket. Owned by the runtime agent.
- Each area lives in `internal/features/<name>` and exposes `Register(mux *http.ServeMux, deps Deps)`. Routes use
  Go 1.22 patterns (`GET /api/hardware-id`). Dependencies on another area are small interfaces you declare.
- `main.go` is wired by the integrator. Do not edit it.

## Rules

- Go 1.26 via Docker only: `scripts/go.sh build ./...`, `scripts/go.sh test ./internal/features/<yours>/...`.
  Never run `go mod tidy` or add a module dependency without saying so in your report.
- Memory matters: stream uploads and archives, bound every buffer, queue and cache.
- Handlers parse, call a use case, answer. Every use case has tests; routes have `httptest` tests.
- Comments are technical, in English, at most 256 characters, with no rationale, ticket keys or names.
- No type assertions without comma-ok, no ignored errors, no panics outside init-time programming errors.
- Do not spawn agents. Do not commit. Do not touch anything outside this folder.
