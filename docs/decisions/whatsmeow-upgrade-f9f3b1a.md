# ADR: upgrade de go.mau.fi/whatsmeow para v0.0.0-20261202155347-f9f3b1a41006

- Status: ACEITO — SEM FORK
- Baseline: `v0.0.0-20261102152715-54038813c47f`
  - Confirmado no binário dentro de `caedpaulofrossard/wacalls:alpine-v1.1.5.1`
    (ID `sha256:42080c064ab62f3615fb2c9d63197863c47a1446c0a6962c2b7300ce84a3a54b`;
    evidência `/tmp/opencode/wacalls-step3.txt:39`).
  - Idêntico ao pin em `go.mod:11` e `go.sum:87-88` do HEAD `d09701e`.
- Alvo: `v0.0.0-20261202155347-f9f3b1a41006` (02/12/2026, latest; 40 commits / 52 arquivos).
- Upstream: `github.com/tulir/whatsmeow` — sem tags/releases, apenas pseudo-versões.

## Âncora de versão (regra obrigatória — plano §1.1)

- `alpine-v1.1.5.1` é **tag Docker**, não tag git. `git tag -l` só contém `v1.0.0`;
  **nenhuma tag git `v1.1.5.1` deve ser criada**.
- O artefato novo chama-se `wacalls:alpine-v1.1.5.1-whatsmeow-<sha>`: deixa explícito
  que é upgrade da versão em produção, não uma linha nova.
- A tag original `alpine-v1.1.5.1` **não é sobrescrita** até autorização humana.
- Rollback = voltar exatamente ao digest `sha256:42080c064ab6...`, reaproveitando o
  mesmo volume `/data` e `--network host` (UDP/WebRTC).
- O binário baseline foi construído com `go1.26.10`; o HEAD declara `toolchain go1.27.3`.
  Se o commit exato que gerou 1.1.5.1 não for identificável, trabalha-se sobre o HEAD,
  exigindo que o `go version -m` da nova imagem difira do baseline **apenas nas linhas
  `dep` explicadas pelo upgrade** (whatsmeow e seus transitives declarados na W0d).
  Qualquer outra divergência indica base errada e bloqueia a promoção.

## Evidências do gate W0

- Símbolos usados pelo WaCalls inalterados (assinaturas literalmente idênticas):
  `NewClient`, `DangerousInternals`, `GetOwnID`/`GetOwnLID`, `SendNode`,
  `WaitResponse`, `CancelResponse`, `EncryptMessageForDevices`, `DecryptDM`,
  `MakeDeviceIdentityNode`, `Connect`, `Disconnect`, `AddEventHandler`,
  `GetUserInfo`, `ErrAlreadyConnected`, `GetLatestVersion`.
- `events.Call*`, `binary.Node/Attrs`, `store/sqlstore`, `types.JID`: sem diff
  (apenas adições: `FBCallEvent`, `MetaAISideChatJID`).
- Símbolos removidos upstream (`IsNewsletterStatus`, `EventAlreadyProcessed`,
  `HandleUnencryptedMessage`) **NÃO** são usados pelo WaCalls.
- Mudanças comportamentais: 7 SEM IMPACTO; `proto: update to v1054751086` = risco
  baixo, mitigado por golden test (T05) com bytes capturados no baseline.
- Toolchain: `go 1.26.0` inalterado; `toolchain go1.27.2 -> go1.27.4` não vinculante
  ao consumidor. Issues #1280/#555 são pré-existentes, não regressões.

## Decisão

Pin exato no `go.mod`. **NENHUMA diretiva `replace`.** Fork apenas se W2/W3 revelar
quebra empírica não prevista neste gate; nesse caso registrar novo ADR antes de agir.

## Consequências

- Call sites em `cmd/server/*` e `internal/wa/socket.go` permanecem intactos.
- Novo `FBCallEvent` cai no default do switch (`cmd/server/session.go:295-314`).
- Contingência: fork de `tulir/whatsmeow` + `replace` se `go build ./...` falhar.
- Publicação, canary e deploy permanecem SKIP até autorização humana explícita.

## Status de rollout (07/12/2026)

- PR #1 (`security` → `main`) **mesclado** em `592a26ff` em 07/12/2026; CI `go`,
  `client` e `secrets` verde.
- PR #2 (`feat/debug-error-digest`, Modo Erros) **aberto**, CI verde, **não mesclado**;
  branches locais limpas.
- whatsmeow permanece no pin `v0.0.0-20261202155347-f9f3b1a41006` — ainda o latest
  upstream em 07/12/2026. Nenhuma atualização adicional desde a decisão.
- Produção intacta em `caedpaulofrossard/wacalls:alpine-v1.1.5.1`, digest
  `sha256:42080c064ab6...`; sem push, tag ou deploy.
- A decisão permanece **SEM FORK** e a âncora continua sendo `alpine-v1.1.5.1`.
- Publicação, canary e deploy continuam **SKIP** até autorização humana explícita.
