# Repository map

Generated from the tracked file list. Build output (`node_modules/`, `dist/`), local
databases (`*.db*`), and compiled binaries are excluded. Regenerate this file rather
than hand-editing it.

## Root

- `.dockerignore`, `.env.example`, `.gitignore`
- `Dockerfile.alpine`, `Dockerfile.debian`
- `LICENSE`, `README.md`
- `go.mod`, `go.sum`

## cmd/

`cmd/server/` — HTTP entrypoint and all server-side glue:

- `main.go`, `server.go`
- `httpapi.go`, `auth.go`, `authapi.go`, `authstore.go`
- `broker.go`, `sessionmanager.go`, `sessionstore.go`
- `callregistry.go`, `callrouting.go`, `callvisibility.go`
- `bridge.go`, `session.go`, `whatsapp.go`
- `webhookstore.go`, `webhook_worker.go`
- Co-located `*_test.go` in `package main`

## internal/

- `internal/wa/` — `socket.go` (whatsmeow adapter)
- `internal/voip/core/` — `types.go`, `voipsocket.go`
- `internal/voip/wanode/` — `jid.go`, `nodeutil.go`
- `internal/voip/signaling/` — `callkey.go`, `relayack.go`, `signaling_build.go`, `signaling_parse.go`
- `internal/voip/transport/` — `stun.go`, `sctprelay.go`, `subscriptions.go`
- `internal/voip/media/` — `codec.go`, `rtp.go`, `srtp.go`, `pcm.go`, `resample.go`, `encryption.go`, `ssrc.go`, `mlow_codec_native.go`
- `internal/voip/media/mlow/` — vendored MLow codec (`encoder.go`, `decoder.go`, `analysis.go`, and the rest of the codec sources), `*_test.go`, `testdata/` vectors, `README.md`, `LICENSE`
- `internal/voip/call/` — `callmanager.go`, `callmanager_media.go`, `callmanager_relay.go`, `callmanager_signaling.go`, `callmanager_srtp.go`, `callstate.go`, `helpers.go`
- `internal/voip/logbuf/` — `logbuf.go`, `dupdetector.go`

## client/

React 19 + Vite 7 SPA.

- Config: `index.html`, `package.json`, `package-lock.json`, `vite.config.ts`, `tsconfig.json`, `tsconfig.node.json`, `tailwind.config.ts`, `postcss.config.js`, `components.json`
- `src/` — `App.tsx`, `main.tsx`, `vite-env.d.ts`
  - `pages/` — `CallsPage.tsx`, `DebugPage.tsx`, `LoginPage.tsx`
  - `components/` — `domain/` (call, history, session), `form/`, `layout/`, `shared/`, `ui/`
  - `hooks/` — call lifecycle, history, audio devices, SDK call
  - `stores/` — Zustand stores (auth, calls, devices, sessions, theme, ui)
  - `lib/` — `api.ts`, `sdk-client.ts`, `query.ts`, `debug-log.ts`, `client-id.ts`, `wiring.ts`, `utils.ts`
  - `services/` — `sessions.ts`, `history.ts`
  - `types/` — `broker.ts`, `call.ts`, `history.ts`, `session.ts`
  - `utils/`, `constants/`, `styles/`

## sdk/

Vanilla TypeScript SDK (npm package, built to `dist/` with tsup; consumed by `client/`
as `file:../sdk`).

- `README.md`, `package.json`, `package-lock.json`, `tsconfig.json`, `tsup.config.ts`
- `src/index.ts`
- `src/core/` — `webrtc.ts`, `emitter.ts`
- `src/utils/` — `pcm.ts`, `worklet-loader.ts`
- `src/worklets/` — `sources.ts`

## docs/

- `README.md` (index), `getting-started.md`, `architecture.md`, `api.md`
- `media-pipeline.md`, `development.md`, `security.md`, `map.md`
