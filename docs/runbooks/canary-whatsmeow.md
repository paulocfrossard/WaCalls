# Canary do upgrade whatsmeow — STATUS: SKIP (sem autorização humana)

## Gate de entrada

W0–W4 verdes; ADR T02 sem fork; PR T11 aberto; credenciais Docker Hub pertencentes
a humano autorizado.

## Execução (NÃO realizada neste plano)

- Publicar apenas tag distinta e derivada: `wacalls:alpine-v1.1.5.1-whatsmeow-<sha>`
  (conforme plano §1.1/T08).
- **NÃO** tocar em `caedpaulofrossard/wacalls:alpine-v1.1.5.1`.
- **NÃO** fazer `docker push`, `git tag` nem deploy em produção sem autorização
  explícita. Nenhuma tag git `v1.1.5.1` deve ser criada.

## Janela e duração

Fora do pico; 30 minutos de observação.

## Monitoramento

- Eventos `CallOffer`/`CallAccept`/`CallTerminate` e pairing QR.
- Taxa de erro HTTP e latência de sinalização.
- CPU/memória do container; logs UDP/DTLS.

## Critérios de abort

Qualquer perda de chamada antes bem-sucedida, falha de pairing, ou erro acima do
baseline → executar `docs/runbooks/rollback-whatsmeow.md` imediatamente.
