# Rollback do upgrade whatsmeow — volta para `alpine-v1.1.5.1`

**Alvo obrigatório:** exatamente `caedpaulofrossard/wacalls:alpine-v1.1.5.1`, ID
`sha256:42080c064ab62f3615fb2c9d63197863c47a1446c0a6962c2b7300ce84a3a54b`.
O sufixo `-rollback` abaixo é só o nome **local** do rebuild; em produção, restaurar
a tag/digest original de 1.1.5.1. Não criar tag git e não sobrescrever a tag original
sem autorização humana (plano §1.1).

## Critérios de acionamento

Falha de pairing/QR, perda de `CallOffer`/`CallTerminate`, erro em chamada após o
upgrade, ou `go version -m` divergente do pin esperado.

## Passo 1 — restaurar dependência

```sh
git checkout <commit-anterior> -- go.mod go.sum
# ou pin manual: go.mau.fi/whatsmeow v0.0.0-20261102152715-54038813c47f
go mod tidy
```

## Passo 2 — reconstruir imagem com contexto limpo

```sh
CTX=$(mktemp -d /tmp/opencode/wacalls-rollback.XXXXXX)
git archive HEAD | tar -x -C "$CTX"
docker build -f "$CTX/Dockerfile.alpine" -t wacalls:alpine-v1.1.5.1-rollback "$CTX"
```

**NUNCA** buildar em diretório com `wacalls.db` — o arquivo contém credenciais do
dispositivo WhatsApp e seria embutido na imagem (`README.md:76-78`).

## Passo 3 — verificar artefato

```sh
docker create --name wacalls-verify wacalls:alpine-v1.1.5.1-rollback
docker cp wacalls-verify:/wacalls /tmp/opencode/wacalls-rollback-bin
go version -m /tmp/opencode/wacalls-rollback-bin | grep whatsmeow
```

Esperado: `dep go.mau.fi/whatsmeow v0.0.0-20261102152715-54038813c47f`.
Conferir também que o restante das linhas `dep` é idêntico ao baseline
(`/tmp/opencode/wacalls-step3.txt`).

## Passo 4 — retornar container (somente com autorização)

```sh
docker stop wacalls && docker rm wacalls
docker run -d --network host --name wacalls --restart=always \
  -v wacalls-data:/data wacalls:alpine-v1.1.5.1-rollback
```

Reaproveitar o **MESMO** volume `/data`. `--network host` é obrigatório (UDP/WebRTC).
O rollback definitivo em produção deve usar a imagem original
`caedpaulofrossard/wacalls:alpine-v1.1.5.1` pelo digest, não o rebuild local.
