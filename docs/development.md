# Development

Contributor workflow: commands, local gates, layout, and conventions. Day-one setup is
in [getting-started](./getting-started.md); module responsibilities are in
[architecture](./architecture.md).

## Canonical commands

There is **no Makefile** — raw `go` / `npm` commands are the contract (and what the
container build runs).

### Server (repo root)

```bash
go vet ./...                          # static checks
gofmt -l .                            # must print nothing (gate must pass before commit)
go build ./...
go test -race -count=1 ./...          # full suite (matches the container build gate)
go test -race -count=1 -run '^TestName$' ./cmd/server/   # single test
```

Notes:
- Tests are co-located `*_test.go` in the same package (server tests are in
  `package main` under `cmd/server/`).
- The container build compiles with `CGO_ENABLED=0` (no cgo needed — MLow is vendored
  pure Go). Run the race suite locally with `CGO_ENABLED=1`.

### Client (`cd client` first — all npm scripts live there)

```bash
npm ci                # lockfile install — the only supported path (never npm install)
npm run build         # tsc -b (type-check gate) && vite build → dist/
npm run dev           # Vite :5173, /api proxy → http://localhost:3001
npm run preview       # serve dist/ WITHOUT /api proxy (see caveats)
```

`client/package-lock.json` is committed, so `npm ci` is the only supported install
path — do not use `npm install`.

Gaps to know (documented so nobody hunts for missing scripts):
- **No `lint` or `test` script** exists in `client/package.json` — the de-facto quality
  gate is `tsc -b` (inside `build`).
- `package.json` declares **no `engines`** field; the Dockerfiles pin Node **22**.

## Local definition of done

The workflows that used to live in `.github/workflows/` are no longer part of this
repository. These are the gates:

```bash
gofmt -l cmd internal && go vet ./... && go build ./... && go test -count=1 ./...   # Go 1.27.3 toolchain
cd client && npm ci && npm run build
cd sdk && npm ci && npm run build
```

Container parity: both Dockerfiles run the same `npm ci` + `tsc -b` + `vite build` and
`go build` steps, so a local pass is a good proxy for the image build.

## Repository layout (docs-relevant)

```
cmd/server/          HTTP entrypoint + all server-side glue (see architecture.md)
internal/wa/         whatsmeow adapter
internal/voip/       core, wanode, signaling, transport, media (+ mlow), call, logbuf
client/              React 19 + Vite 7 SPA (see architecture.md for the src map)
sdk/                 vanilla TypeScript SDK (npm package, built to `dist/` with tsup;
                     consumed by `client/` as `file:../sdk`)
docs/                this tree
```

Every behavior change needs a verification criterion. State the preconditions, the
steps, the risks, and how to verify the result before you open the change.

## Database

SQLite via `modernc.org/sqlite` (pure Go). Six tables are created idempotently at
startup (`CREATE TABLE IF NOT EXISTS`) by two stores:

| Table | Store | Purpose |
|---|---|---|
| `sessions` | `cmd/server/sessionstore.go` | Linked WhatsApp accounts (id, name, JID, paired flag) |
| `users` | `cmd/server/authstore.go` | Login accounts (username, bcrypt hash, role) |
| `api_keys` | `cmd/server/authstore.go` | API keys (SHA-256 hash + display prefix, revocable) |
| `sessions_auth` | `cmd/server/authstore.go` | Browser sessions (hashed token, expiry, revocation) |
| `audit_log` | `cmd/server/authstore.go` | Auth audit trail (30-day retention) |
| `webhooks` | `cmd/server/webhookstore.go` | Webhook registrations (url, secret, event filter) |

- Path: `-db` flag (default `wacalls.db`, working directory).
- `wacalls.db*` files are **gitignored** and hold WhatsApp session secrets — never
  commit them (see [security](./security.md)).
- No migration framework; schema is CREATE-IF-NOT-EXIST only.

## Client conventions

- Import alias `@/` → `client/src` (Vite `resolve.alias`).
- Server state → TanStack Query; UI/device/session-runtime state → Zustand stores.
- API access goes through `services/*` on top of `lib/api.ts` (which attaches
  `X-Client-Id`); SSE goes through the SDK's EventSource (`sdk/src/index.ts`),
  with the typed `BrokerEvent` union in `client/src/types/broker.ts`.
- No client-side router — pages are component state.

## Debugging

- Server: `-debug` (verbose, incl. whatsmeow internals), `-debug-log` (diagnostic ring,
  default on) + `GET /api/debug/logs` or the client Debug page.
- Media path specifics: [media-pipeline](./media-pipeline.md).

## Docs workflow

- This tree is the expanded documentation; root `README.md` stays short and links here.
- Anything asserted in `docs/` must trace to code or CI.
- Status tables are code-verified and date-stamped — when the code changes, update the
  matching doc in the same change.
