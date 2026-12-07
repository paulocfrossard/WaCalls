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

Faça um **pin manual/revert** da linha em `go.mod`: **não** use
`git checkout <commit-anterior>` e não troque de branch. Se o upgrade estiver em um
commit isolado, `git revert <sha>` é aceitável; caso contrário edite a dependência
diretamente:

```sh
# go.mod — linha da dependência:
go.mau.fi/whatsmeow v0.0.0-20261102152715-54038813c47f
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
docker cp wacalls-verify:/usr/local/bin/wacalls /tmp/opencode/wacalls-rollback-bin
go version -m /tmp/opencode/wacalls-rollback-bin | grep whatsmeow
```

Esperado: `dep go.mau.fi/whatsmeow v0.0.0-20261102152715-54038813c47f`.
Conferir também que o restante das linhas `dep` é idêntico ao baseline
(`/tmp/opencode/wacalls-step3.txt`).

## Passo 4 — retornar container (somente com autorização)

```sh
docker stop wacalls && docker rm wacalls
docker run -d --network host --name wacalls --restart=always \
  -v bfab82d2ac59bb35a733dc1d8d381de5ca1fd3e126e250f083200d289c25b88f:/data \
  wacalls:alpine-v1.1.5.1-rollback \
  /usr/local/bin/wacalls -static /app/client/dist -addr :6060 -db /data/wacalls.db -auth-disabled
```

- **Volume:** a produção usa um volume **anônimo**, identificado pelo ID completo
  `bfab82d2ac59bb35a733dc1d8d381de5ca1fd3e126e250f083200d289c25b88f`, montado em
  `/data`. Use `-v <id-completo>:/data`; **nunca** `-v wacalls-data:/data` — esse nome
  não existe na produção e criaria um volume vazio, sem as sessões pareadas.
- **Rede/porta:** `--network host` é obrigatório (UDP/WebRTC); o processo escuta em
  `:6060`. A imagem nova traz o binário em `/usr/local/bin/wacalls` e o client em
  `/app/client/dist` (a imagem antiga usava `/wacalls` e `/opt/client/dist`).
- **Auth:** o binário da imagem `alpine-v1.1.5.1` é pré-auth e não contém strings de
  auth. Para o rebuild local reproduzir esse comportamento, use `-auth-disabled`
  (**inseguro**: apenas dev/isolado). Para habilitar a tabela de usuários, omita
  `-auth-disabled` e defina `WACALLS_ADMIN_PASSWORD`, que cria o primeiro admin
  quando a tabela está vazia.

Reaproveitar o **MESMO** volume `/data` é obrigatório para manter o pairing.
O rollback definitivo em produção deve usar a imagem original
`caedpaulofrossard/wacalls:alpine-v1.1.5.1` pelo digest, não o rebuild local. Não
criar tag git, não sobrescrever a tag original e não fazer push/deploy sem
autorização humana.
