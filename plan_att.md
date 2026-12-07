# Plano "Modo Erros" — aba Debug (handoff)

> Consolidado de 4 planos gerados na sessão e submetido ao voto de 9 deputados (senadores).
> Nenhum código, build, commit, push, tag ou deploy foi executado. Escopo client-only.

---

## 1. Escopo e objetivo

**Escopo:** somente `client/src/pages/DebugPage.tsx`, helpers puros em `client/src/lib/debug-log.ts` e `client/src/lib/debug-group.test.ts`. Zero mudança em servidor, API, ring (`internal/voip/logbuf`) ou dependências.

**Objetivo:** diminuir a saída e melhorar a leitura do erro na aba Debug — de até 500 linhas com JSON cru para um digest de causas, sem perder nenhum evento (export completo preservado).

---

## 2. Voto dos senadores (9 deputados, 33 ideias)

Deputados: `explore`, `performance-engineer`, `full-stack-builder`, `frontend-developer`, `backend-developer`, `golang` (skill como lens), `frontend-code-review` (skill), `browser` (skill), `code-review` (skill). Todos votaram em modo somente leitura.

| ID | Ideia | SIM | NÃO | ABST | Situação |
|---|---|---|---|---|---|
| I01 | Seletor Erros / Avisos+ / Tudo com default Erros | 8 | 0 | 1 | Aprovada |
| I02 | Agrupar eventos por fingerprint de causa | 9 | 0 | 0 | Aprovada |
| I03 | Normalizar IDs, dígitos, URL e timestamp antes do hash | 8 | 0 | 1 | Aprovada |
| I04 | Anti-colisão: origin + level + kind + source + msg na chave | 8 | 0 | 1 | Aprovada |
| I05 | Toggle separar por call_id ou mensagem crua | 9 | 0 | 0 | Aprovada |
| I06 | Linha compacta com fields colapsados | 8 | 0 | 1 | Aprovada |
| I07 | Fields em chave=valor com ordem de prioridade | 8 | 0 | 1 | Aprovada |
| I08 | ×N + taxa/min + burst + sparkline Unicode de 12 buckets | 7 | 1 | 1 | Aprovada com ressalva a11y |
| I09 | Dica de ação por origem | 7 | 1 | 1 | Aprovada |
| I10 | Health strip com causa tipada, nunca inferida por msg | 8 | 1 | 0 | Aprovada com ressalva |
| I11 | Copiar diagnóstico + Tentar agora | 7 | 1 | 1 | Aprovada com ressalva |
| I12 | Auto-telemetria estática na página, sem medir ms no render | 4 | 4 | 1 | Fase 2, contencionada |
| I13 | Type guard de nível + severidade máxima do grupo | 8 | 1 | 0 | Aprovada |
| I14 | Sort estável por seq + pílula "N novos" | 9 | 0 | 0 | Aprovada |
| I15 | Agrupar só na apresentação, sem duplicar dedup/rate-limit | 7 | 0 | 2 | Aprovada |
| I16 | Causa → consequência com estrutura, não opacidade | 3 | 3 | 3 | Fase 2, contencionada |
| I17 | Atalhos e/w/a, barra, c, f, Enter, Esc + aria-keyshortcuts | 4 | 1 | 4 | Aprovada com ressalva |
| I18 | Três exports: resumo, tudo, diagnóstico | 8 | 0 | 1 | Aprovada |
| I19 | A11y: role=log, aria-live=off, details/summary, contraste, reduced-motion | 7 | 0 | 2 | Aprovada |
| I20 | useMemo + React.memo + cap de 50 grupos | 6 | 1 | 2 | Aprovada com ressalva |
| I21 | Testes puros + invariante sum(count) == filtered.length | 8 | 0 | 1 | Aprovada |
| I22 | Persistir modo em localStorage com leitura única | 3 | 3 | 3 | Fase 2, contencionada |
| I23 | Flag client-side, 3 commits e DoD | 2 | 0 | 7 | Aprovada |
| I24 | Escopo restrito a DebugPage + helpers + testes | 6 | 0 | 3 | Aprovada |
| I25 | Contrato TS explícito de funções puras | 7 | 0 | 2 | Aprovada |
| I26 | Mapa por arquivo e árvore de componentes | 1 | 0 | 8 | **Excluída** (menos de 2 votos) |
| I27 | Orçamento numérico estendendo o bloco Tuning atual | 6 | 1 | 2 | Aprovada |
| I28 | Registro de riscos | 3 | 0 | 6 | Aprovada |
| I29 | Trade-offs documentados | 4 | 0 | 5 | Aprovada |
| I30 | Copy mantém formato atual com iso; zero rede e zero dependência | 8 | 0 | 1 | Aprovada |
| I31 | Constantes centralizadas no bloco existente | 5 | 1 | 3 | Aprovada |
| I32 | Invariantes de aceite explícitas | 5 | 0 | 4 | Aprovada |
| I33 | Modelo ErrorGroup com first/last, callIds e severidade máxima | 8 | 0 | 1 | Aprovada |

**Resultado:** 32 de 33 ideias aprovadas com ao menos 2 votos SIM. Única excluída: I26. Redundâncias fundidas: I18+I30 (exports), I12+I27 (orçamento e telemetria), I23+I28+I32 (entrega), I02+I33+I03+I04+I05 (núcleo).

---

## 3. Correções obrigatórias vindas dos votos contrários

1. I30: o Copy atual injeta `iso` (`DebugPage.tsx:434`); "byte-idêntico" significa manter o formato **atual com iso**, não o `DebugEvent` cru.
2. I10: nunca inferir causa por `msg` — usar `ApiError.status`, `AbortError`, throw do `parsePayload`; causa sem dado tipado recebe rótulo "aproximada".
3. I04: eventos do servidor não trazem `name`/`status` tipados; `fields.name` existe só em eventos locais (`errFields`). A chave é de apresentação, não classificação semântica.
4. I08: sparkline exige equivalente textual (`aria-label` com os 12 buckets + taxa/min).
5. I16: consequências usam estrutura/indentação, não opacidade, para preservar contraste >= 4,5:1.
6. I12: 4 votos contrários — medição de ms vai para teste/DevTools; telemetria na página é texto estático derivado.
7. I20: a prop `now` (tick de 1 s) invalida `React.memo`; pré-formatar idade por grupo ou aceitar o re-render e medir.
8. I14: chave estável é `seq` (int64), não `ts` — timestamps empatam e vêm de clocks distintos.
9. I15: `×N` e taxa são derivados da janela visível, não do tráfego real; o ring já limita a 5/s por chamada.
10. I01: o default Erros não pode esconder os warns do `dup-detector`; o contador de sinais inclui `warn` e `ALERT_SOURCES`.
11. I13: níveis são contrato fechado; o defeito real é `fatal`/`critical` virarem `info` e sumirem no `LEVEL_RANK` (`:100,411`).
12. I17: checar colisão com atalhos do AppShell antes de fixar as teclas.
13. I18: clipboard é superfície PII/admin-only; "Copiar tudo" nunca é padrão.
14. I31 e I27: estender o bloco `Tuning` existente (`:31-36`), sem duplicar orçamentos nem criar arquivo "god constants".

---

## 4. Plano final detalhado

**A. Núcleo puro** — `normalizeMessage`, `fingerprint` = `origin|level|source|kind|normalizeMessage(msg)`, `eventKind` (tipado, com fallback), `groupEvents` e `ErrorGroup` com `first/last`, `callIds readonly`, severidade máxima. Aceite: `groupedEvents === totalEvents`; chaves estáveis com dados voláteis diferentes; ring desabilitado produz Digest vazio sem erro.

**B. Health strip** — união discriminada `PollState` com `status` em `ok|stale|degraded|fail|expired|ring-disabled` e `cause` com `kind` em `http|timeout|payload|auth`, `value` e `approx`. `ring-disabled` é estado explícito (`-debug-log` default false, `main.go:27,40`). Ações: Tentar agora (reusa `pollOnce`, respeita `busyRef`/`abortRef`) e Copiar diagnóstico.

**C. Apresentação e a11y** — seletor Erros/Avisos+/Tudo; linha `[NÍVEL] origem · causa · ×N · taxa/min · janela · calls`; fields em `<details>/<summary>` com `chave=valor` priorizados (`call_id, err, name, status, gap_ms, relay, reason`) e `msgs/windowMs/bytes` agrupados como volume; sparkline com texto alternativo; dica por `source` como texto; ordem por severidade, `lastTs`, `count`, `seq`; pílula "N novos" como botão; cap de 50 grupos; correção do badge `debug` (~4,39:1 em `:183-188`) e `motion-reduce` nos chips (`:170-171`). Fase 2: causa→consequência por estrutura.

**D. Export e testes** — Copiar resumo, Copiar tudo (`filtered` + `iso`, formato atual intacto), Copiar diagnóstico. `debug-group.test.ts` com 11 casos: normalização, anti-colisão, contagem, taxa, cap, severidade máxima, invariante `sum(count) === filtered.length`, `parseTimestamp` inválido sem reordenar a timeline e string exata do Copiar tudo.

**E. Orçamento e verificação** — linhas DOM de 500 para <= 30 no modo Erros; nós DOM de ~2500-3500 para ~300; causa na primeira linha; zero rede nova; zero dependência nova. Verificação por aria snapshot, `network.get`, Lighthouse e CPU trace.

**F. Entrega** — três commits: (1) helper puro, tipos, constantes e testes; (2) `DebugPage` consome grupos, health strip e a11y; (3) DoD, orçamento, riscos e escopo. Flag `localStorage["wacalls.debug.digest"] = v1|v2` (client-side, sem relação com `-debug-log`). Rollback: reverter `DebugPage.tsx`, remover helper/teste e flag.

---

## 5. Skills mapeados (`skill-librarian`, registro global)

`frontend-test-patterns` (`/home/usuario/.config/opencode/skills/frontend-test-patterns/SKILL.md:3-6,19,43-58`) — AAA com happy/edge/error e invariante computável. `ui-styling` (`ui-styling/SKILL.md:24-29,36-47`) — primitivas acessíveis e design tokens. `frontend-code-review` (`frontend-code-review/SKILL.md:44-60`) — contraste, HTML semântico, reduced-motion, `unknown` em vez de `any`. `verify` (`verify/SKILL.md:22-49`) — verificação runtime em browser, não import-and-call. `conventional-git` (`conventional-git/SKILL.md:22-37`) — commits feat/test/fix. `code-simplification` (`code-simplification/SKILL.md:14,34-59`) — helpers puros sem reimplementar regras da camada de coleta. `react-component` (`react-component/SKILL.md:15-18,31-36,47-49`) — apenas strict TS e composição; pré-requisitos Next.js 15/RSC não se aplicam ao client Vite. `golang` (`golang/SKILL.md:11-21,23-25`) — disciplina `errors.Is/As`: causa por campo tipado, nunca por substring da mensagem. `testing-strategy` é Python/pytest-only, não se aplica.

Observação proposta, **não enfileirada**: agrupamento de apresentação deve consumir identidade e causa de quem coleta; não deve reimplementar dedup nem rate-limit; classificar causa por campo tipado ou código, nunca por string de mensagem.

---

## 6. Tasks menores (decomposição `@agents-call`)

| Task | Resumo | Situacao de aprovação | Agente | Agente de revisão | Melhorias possiveis | Skills |
|---|---|---|---|---|---|---|
| D01 | Definir contrato TS explícito e modelo ErrorGroup em debug-log.ts | Aprovada 7 SIM (I25, I33) | frontend-developer | reviewer-sub | Usar unknown + narrowing; espelhar call_id snake_case e callId camelCase | frontend-code-review, react-component (strict TS only), golang |
| D02 | Centralizar constantes no bloco Tuning e estender orçamento numérico | Aprovada 5 e 6 SIM (I31, I27) | frontend-developer | reviewer-sub | Estender :31-36 sem duplicar e sem arquivo god constants | code-simplification, verify |
| D03 | Type guard que eleva nível desconhecido à severidade máxima | Aprovada 8 SIM 1 NAO (I13) | frontend-developer | reviewer-sub | fatal e critical nao podem virar info em :100 e :411 | golang, frontend-code-review |
| D04 | Normalização deterministica e anti-colisao origin/level/kind | Aprovada 8 SIM (I03, I04) | frontend-developer | code-review (skill) | Servidor nao traz name/status tipados; fallback sem classificacao semantica | code-simplification, frontend-code-review |
| D05 | Fingerprint agrupando por call/mensagem so na apresentacao | Aprovada 9, 9 e 7 SIM (I02, I05, I15) | frontend-developer | reviewer-sub | Contagem e taxa são da janela visível; nao ressuscitar eventos descartados | code-simplification, golang |
| D06 | Helpers puros de filtro Erros/Avisos+/Tudo sobre os grupos | Aprovada 8 SIM (I01) | frontend-developer | reviewer-sub | Default Erros nao pode esconder warns do dup-detector | react-component, frontend-code-review |
| D07 | Health strip com causa tipada, nunca inferida por msg | Aprovada 8 SIM 1 NAO (I10) | frontend-developer | code-review (skill) | Usar ApiError.status, AbortError e parsePayload; incluir ring-disabled | ui-styling, frontend-code-review, golang |
| D08 | Mapa origem para dica de acao por tabela tipada | Aprovada 7 SIM 1 NAO (I09) | frontend-developer | reviewer-sub | Dica como texto, nao tooltip; estender ALERT_SOURCES existente | ui-styling, frontend-code-review |
| D09 | Seletor, sort estavel por seq e pilula N novos | Aprovada 8 e 9 SIM (I01, I14) | frontend-developer | phoenix_sub | Chave estavel e seq, nao ts; pilula como botao sem auto-scroll | ui-styling, react-component |
| D10 | Linha compacta com fields colapsados e chave=valor priorizados | Aprovada 8 SIM (I06, I07) | frontend-developer | phoenix_sub | details/summary; title é inalcançável por teclado | ui-styling, frontend-code-review, react-component |
| D11 | ×N, taxa e sparkline com equivalente textual, sem medir tempo | Aprovada com ressalva 7 SIM 1 NAO (I08) | frontend-developer | phoenix_sub | aria-label com os 12 buckets e taxa/min obrigatorios | ui-styling, frontend-code-review |
| D12 | Copiar diagnóstico no formato atual com iso e ligar Tentar agora | Aprovada com ressalva 8 e 7 SIM (I30, I11) | frontend-developer | reviewer-sub | clipboard é superficie PII/admin-only; reusar busyRef e abortRef | verify, frontend-test-patterns |
| D13 | A11y completa e atalhos com aria-keyshortcuts | Aprovada 7 e 4 SIM (I19, I17) | frontend-developer | phoenix_sub | Corrigir badge debug ~4,39:1 em :183-188; motion-reduce; checar colisao de atalhos | frontend-code-review, ui-styling |
| D14 | Memo e cap 50 mantendo prop now estavel | Aprovada com ressalva 6 SIM 1 NAO (I20) | frontend-developer | code-review (skill) | Pre-formatar idade por grupo para nao invalidar React.memo | code-simplification, frontend-code-review |
| D15 | Fase 2 opcional: telemetria estatica sem medir ms no render | Contencionada 4 SIM 4 NAO (I12) | frontend-developer | reviewer-sub | Medição real fica em teste/DevTools; nao usar aria-live na telemetria | verify, code-simplification |
| D16 | Fase 2 opcional: causa para consequencia sem opacidade | Contencionada 3 SIM 3 NAO (I16) | frontend-developer | code-review (skill) | Usar estrutura/indentacao; opacidade quebra contraste | ui-styling, frontend-code-review |
| D17 | Fase 2 opcional: persistir modo em localStorage com leitura unica | Contencionada 3 SIM 3 NAO (I22) | frontend-developer | reviewer-sub | Sem effect de sincronizacao; default Erros se hidratacao divergir | react-component, code-simplification |
| D18 | Publicar tres exports e testes puros com invariante de contagem | Aprovada 8 SIM (I18, I21) | frontend-developer | reviewer-sub | sum(count)==filtered.length; parseTimestamp invalido nao reordena; Copiar tudo com iso | frontend-test-patterns, verify |
| D19 | Flag client-side, tres commits, DoD e escopo restrito | Aprovada 2 e 6 SIM (I23, I24) | devops-engineer | verifier | Flag nao se confunde com -debug-log do Go; commits convencionais | conventional-git, verify |
| D20 | Registrar riscos, trade-offs e invariantes de aceite | Aprovada 3, 4 e 5 SIM (I28, I29, I32) | technical-writer | verifier | Incluir risco PII no clipboard e colisao de atalhos | writing-plans, verify |

---

## 7. Estado das tasks

Todas as 20 tasks estao **prontas para execucao** no grafo `D01 → D02 → D03 → D04 → D05 → D06 → D07 → D09 → D18` (Wave 1, P0), seguido de `D08, D10, D11, D12, D13, D14, D19` (Wave 2, P1) e `D15, D16, D17, D20` (Wave 3, P2, fase 2 opcional). Ciclos: nenhum. Paralelismo latente suprimido pelo phasing: D02 com D03; D06 com D07; D08 com D10, D11 e D12; D15 com D16 e D17.

`@agents-call` reportou 33 steps contra 15 disponiveis (over budget), por isso as waves ficaram sequenciais. D15, D16 e D17 sao opcionais e desligaveis; I26 nao gerou task. Nenhuma task foi executada e nenhum arquivo de codigo foi alterado ate aqui.

---

## 8. Execução e QA (registro pós-implementação)

Status: **concluído** em 2026-12-06. Waves executadas com paralelismo por arquivo (helper+testes em paralelo com `DebugPage`), depois QA estático e runtime em paralelo. Nenhuma mudança em servidor, API, ring, dependências ou arquivos fora desta pasta.

### 8.1 Decisões tomadas (autônomas, dentro do escopo)

1. **Versão/default:** v2 (digest) é o default; `localStorage["wacalls.debug.digest"] = "v1"` restaura a visão clássica. Toggle na página persiste a escolha com leitura única no mount, sem effect de sincronização. Nenhuma surfaces nova de rede.
2. **Chave de grupo:** `origem|source|kind|msg normalizada`. `level` **não** entra na chave — uma causa que escala `warn → error` permanece um único grupo com severidade máxima (I33 prevalece sobre a literalidade de I04). Toggle de separação: `causa` (default) / `call_id` / `mensagem crua`.
3. **Timestamps:** inválidos mapeiam para `0`, nunca para `Date.now()`, para não reordenar a timeline.
4. **Causa:** somente por campos tipados (`ApiError.status`, `AbortError`/`TimeoutError`, erro tipado do `parsePayload`); nunca por substring de `msg`. Sem dado tipado → rótulo `(aproximada)`.
5. **`ring-disabled`:** estado explícito inferido de 3 polls vazios bem-sucedidos e marcado como aproximado — o endpoint Go não expõe o valor da flag `-debug-log`.
6. **Fase 2:** telemetria estática (sem medir ms no render) e causa→consequência por estrutura/indentação (sem opacidade) incluídas. Persistência do modo de filtro (I22, contencionada) **não** implementada; só o flag de versão é persistido.
7. **Limiares centralizados:** 3 polls vazios e 15 s de staleness vivem no bloco Tuning da página e são injetados no helper, sem duplicação de constantes.

### 8.2 Invariantes de aceite

- `sum(count) === filtered.length` no pipeline real (`filterEvents → groupEvents → matchesDigestMode → limitGroups`) e nos testes.
- `×N` e taxa/min derivados apenas da janela visível; o ring já limita a 5/s por chamada.
- Cap de 50 grupos é apenas apresentação: nenhum evento é descartado.
- `Copy tudo` = `{...ev, iso}` com indentação de 2 espaços, byte-idêntico ao formato anterior para `ts` válido; fallback seguro para `ts` inválido.
- `seq` (int64) é a chave estável; `ts` apenas ordena.
- Zero inferência de causa por mensagem, zero rede nova, zero dependência nova; escopo restrito a `client/src/pages/DebugPage.tsx`, `client/src/lib/debug-log.ts`, `client/src/lib/debug-group.test.ts` + este registro.

### 8.3 Orçamento / DoD

- Modo Erros: até 50 `<li>` de grupo (typicamente ≤ 30), contra até 500 linhas cruas do modo clássico; uma linha por causa em vez de uma por evento.
- Causa tipada na primeira linha de cada grupo; sparkline de 12 buckets com equivalente textual (`aria-label` com os 12 valores + taxa/min).
- Telemetria estática derivada de constantes; nenhuma medição de tempo no render.

### 8.4 Riscos / trade-offs

- Clipboard é superfície PII/admin-only: `Copiar tudo` nunca é padrão e traz aviso explícito de dados sensíveis.
- Atalhos `e/w/a/c/f/Enter/Esc`: AppShell não possui atalhos (verificado); handler ignora inputs e não rouba Enter de `<summary>`/botões; `aria-keyshortcuts` só é anunciado no v2, onde os atalhos estão ativos.
- Agrupamento é de apresentação: não reimplementa dedup nem rate-limit da camada de coleta.
- Normalização pode agrupar mensagens que diferem apenas por dígitos/URL/ID — por design; `mensagem crua` restaura a distinção.
- Sem browser MCP neste ambiente: verificação runtime feita em jsdom (`react-dom/client` + `act`), não Lighthouse/CPU trace reais (I12: medição real fica para DevTools).

### 8.5 Portas de qualidade

- `npx tsc -b`: **PASS**.
- `npx vitest run`: 4 arquivos, **59 testes PASS** (25 novos testes puros).
- `npm run build` (`tsc -b && vite build`): **PASS** — 1757 módulos; `DebugPage` 20,04 kB (6,78 kB gzip).
- `git diff --check`: **PASS**.
- Revisão estática (`reviewer-sub`): **PASS** sem CRITICAL/HIGH; 6 findings (2 MEDIUM + 4 LOW) — todos corrigidos: Enter em `<summary>`, vazamento de `levelFilter` no v2, baseline de "N novos" por chave, `aria-keyshortcuts` no v1, `iso` seguro para `ts` inválido e testes dos builders reais + pipeline composto.
- Verificação runtime (jsdom, 8 checks): **PASS 8/8** — `role=log`/`aria-live=off`, chips, health strip, sinais do `dup-detector` visíveis no default Erros, sparkline com 12 buckets e taxa, `<details>` com `chave=valor`, atalhos + Escape, fallback v1 com raw log, `Copy tudo` com `iso` e forma original. Zero erros/unhandled. Reexecução pós-correções: **PASS 11/11** (8 checks originais + 3 rechecks: v2 sem herdar filtro, Enter em `<summary>` sem retry, sem `aria-keyshortcuts` no v1, `Copy tudo` inalterado). Resíduo jsdom: o toggle nativo de `<summary>` por Enter não é sintetizado pelo jsdom (BLOCKED nesse ambiente); o contrato da aplicação — não chamar `preventDefault()` nem disparar retry — foi verificado como PASS.
- Lighthouse / CPU trace / aria snapshot de browser: **BLOCKED** (sem ferramenta de browser); registrado como resíduo deliberado, não como aprovação.

### 8.6 Entrega

Três commits convencionais: (1) `test(debug)` + helper puro/tipos/constantes; (2) `feat(debug)` consumindo grupos, health strip e a11y; (3) `docs(debug)` com DoD, orçamento, riscos e QA. Sem push, tag ou deploy. Rollback: reverter os três commits (ou alternar o flag para `v1` para voltar à visão clássica sem revert).
