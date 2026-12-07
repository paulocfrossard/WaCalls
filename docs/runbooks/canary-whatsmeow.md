# Canary do upgrade whatsmeow — STATUS: SKIP (sem autorização humana)

## Gate de entrada

- PR #1 (`security` → `main`) **mesclado** em 2026-12-07 no commit `592a26ff`;
  CI `go`/`client`/`secrets` verde.
- PR #2 (`feat/debug-error-digest`, Modo Erros) **aberto**, CI verde, **não mesclado**;
  branches locais limpas.
- ADR sem fork; whatsmeow segue no pin `v0.0.0-20261202155347-f9f3b1a41006`
  (latest upstream em 07/12); produção intacta em
  `caedpaulofrossard/wacalls:alpine-v1.1.5.1`, digest `sha256:42080c064ab6...`.
- Credenciais Docker Hub pertencentes a humano autorizado.

## Execução (NÃO realizada — STATUS: SKIP)

- Publicar apenas tag distinta e derivada: `wacalls:alpine-v1.1.5.1-whatsmeow-<sha>`
  (conforme plano §1.1/T08; `<sha>` = curto do commit do upgrade).
- Subir o canary em `:8081` com **volume isolado** — nunca o volume anônimo da produção:

  ```sh
  docker run -d --name wacalls-canary -p 8081:8081 \
    -v wacalls-canary-data:/data \
    -e WACALLS_ADMIN_PASSWORD='choose-a-strong-one' \
    wacalls:alpine-v1.1.5.1-whatsmeow-<sha> \
    /usr/local/bin/wacalls -static /app/client/dist -addr :8081 -db /data/wacalls.db
  ```

- **Auth:** `WACALLS_ADMIN_PASSWORD` cria o primeiro admin quando a tabela de
  usuários está vazia (use no canary). `-auth-disabled` preserva o comportamento
  pré-auth da produção, mas é **inseguro** — apenas dev/isolado; não usa senha e
  não cria admin.
- Verificar o binário da imagem nova (`/usr/local/bin/wacalls`):

  ```sh
  docker cp wacalls-canary:/usr/local/bin/wacalls /tmp/opencode/wacalls-canary-bin
  go version -m /tmp/opencode/wacalls-canary-bin | grep whatsmeow
  ```

  Esperado: `dep go.mau.fi/whatsmeow v0.0.0-20261202155347-f9f3b1a41006`; qualquer
  divergência nas demais linhas `dep` bloqueia a promoção.
- **NÃO** tocar em `caedpaulofrossard/wacalls:alpine-v1.1.5.1`.
- **NÃO** fazer `docker push`, `git tag` nem deploy em produção sem autorização
  explícita. Nenhuma tag git `v1.1.5.1` deve ser criada; a tag original não é
  sobrescrita.

**STATUS: SKIP** — nada acima foi executado; publicação, canary e deploy seguem
bloqueados até autorização humana explícita.

## Janela e duração

Fora do pico; 30 minutos de observação.

## Monitoramento

- Eventos `CallOffer`/`CallAccept`/`CallTerminate` e pairing QR.
- Taxa de erro HTTP e latência de sinalização.
- CPU/memória do container; logs UDP/DTLS.

## Critérios de abort

Qualquer perda de chamada antes bem-sucedida, falha de pairing, ou erro acima do
baseline → executar `docs/runbooks/rollback-whatsmeow.md` imediatamente.
