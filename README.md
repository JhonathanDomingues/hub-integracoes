# Hub de Integrações

Integrador entre APIs com **duas implementações do mesmo serviço**, uma em **Python (FastAPI)** e outra em **Go (net/http)**, presas a um contrato único (`contract/openapi.yaml` + `contract/routes.yaml`). A mesma suíte black-box (`contract-tests/`) roda sem alterações contra as duas.

O hub faz dois trabalhos típicos de integração:

- **Agrega APIs públicas brasileiras** (BrasilAPI, ViaCEP, Open-Meteo) numa resposta única, com fallback e degradação graciosa.
- **Roteia eventos para webhooks**: recebe um evento assinado (por exemplo, o fim de uma execução no `painel-robos`), aplica um mapeamento declarativo de campos e entrega a cada destino com retry, circuit breaker, idempotência e dead-letter queue.

```mermaid
flowchart LR
    subgraph clientes[Clientes]
        U[Usuário / sistema]
        P[painel-robos<br/>webhook run.finished]
    end

    subgraph hub[hub-integracoes: Python :8001 ou Go :8002]
        API[API HTTP<br/>request_id, logs JSON, /metrics]
        AG[Agregação<br/>/empresas /cep /feriados]
        EV[Eventos<br/>HMAC, idempotência]
        RT[(contract/routes.yaml<br/>rotas + mapeamento)]
        RES[Cache TTL, retry com jitter,<br/>circuit breaker por conector]
        ST[(Store<br/>memória ou Postgres)]
    end

    subgraph externos[Conectores, base_url configurável]
        BA[BrasilAPI<br/>CNPJ, CEP v2, feriados]
        VC[ViaCEP]
        OM[Open-Meteo]
        WH1[Webhook chat]
        WH2[Webhook auditoria]
    end

    U --> API --> AG
    P -- X-Signature + X-Delivery-Id --> API --> EV
    AG --> RES
    EV --> RT
    EV --> RES
    EV -- idempotência e DLQ --> ST
    RES --> BA & VC & OM & WH1 & WH2
```

> Nos testes, no `docker-compose` e no benchmark, todos os conectores apontam para o `mock-server/`, que imita as APIs reais e aceita modos de falha (lento, 500, timeout). Nenhum teste depende de rede externa. Todos os dados (CNPJs, empresas) são **fictícios**.

## Agregação com fallback

`GET /empresas/{cnpj}` valida o CNPJ (dígitos verificadores, inclusive o **CNPJ alfanumérico** da IN RFB 2.229/2024), busca a empresa e então dispara **em paralelo** a corrida de CEP e a busca do clima:

```mermaid
sequenceDiagram
    autonumber
    participant C as Cliente
    participant H as Hub
    participant BC as BrasilAPI CNPJ
    participant BP as BrasilAPI CEP v2
    participant V as ViaCEP
    participant O as Open-Meteo

    C->>H: GET /empresas/12345678000195
    H->>H: valida DV (400 se inválido, sem chamar ninguém)
    H->>BC: GET /cnpj/v1/{cnpj} (timeout, retry, breaker)
    BC-->>H: razão social, situação, CEP
    par corrida de CEP: o primeiro SUCESSO vence
        H->>BP: GET /cep/v2/{cep}
    and
        H->>V: GET /ws/{cep}/json/
    end
    alt ViaCEP responde primeiro
        V-->>H: endereço (vence a corrida)
        BP-->>H: coordenadas (continua, é a única fonte de lat/lon)
    else BrasilAPI responde primeiro
        BP-->>H: endereço + coordenadas
        H--xV: cancela a chamada perdedora
    else BrasilAPI falha (500, timeout, breaker aberto)
        BP--xH: falha, sai da disputa
        V-->>H: endereço (fallback)
    end
    opt há coordenadas
        H->>O: GET /forecast?latitude=..&longitude=..
        O-->>H: clima atual
    end
    H-->>C: 200 {cnpj, razao_social, situacao, endereco{..., fonte}, clima|null, fontes[], erros[], parcial}
```

Se só a BrasilAPI CNPJ falhar, não há o que devolver: `503 fonte_indisponivel` (com `Retry-After` quando o breaker está aberto). Qualquer outra falha vira `parcial: true`, com o motivo em `erros` (`http_500`, `timeout`, `conexao`, `circuito_aberto`...). Se as duas fontes de CEP caírem, o endereço vem dos dados do próprio CNPJ (`fonte: "brasilapi:cnpj"`).

## Imagens (geradas por execução real)

**Resposta da agregação** (`scripts/render_terminal.py`, saída real do `curl` contra a versão Python):

![curl /empresas](docs/terminal-empresa.svg)

**Circuit breaker abrindo** com o mock em modo 500 (versão Go): duas requisições fazem 3 tentativas cada; na 5ª falha seguida o breaker abre, a 3ª requisição falha em 0,04 ms sem tocar a API e o hub devolve `Retry-After`:

![breaker abrindo](docs/terminal-breaker.svg)

**Trecho de `/metrics`** logo depois, com o breaker da BrasilAPI aberto (`2`):

![metrics](docs/terminal-metrics.svg)

**Swagger** servido a partir do contrato (as duas versões publicam o mesmo `openapi.yaml`):

![Swagger](docs/swagger.png)

**Benchmark** ([metodologia e tabela completa](docs/benchmark.md)):

![Benchmark](docs/benchmark.png)

## Python × Go

Mesmo contrato, mesmos testes de contrato, mesmas mensagens de log e nomes de métricas. O que muda:

| | Python (FastAPI + httpx) | Go (net/http + errgroup) |
|---|---|---|
| Vazão, leitura em cache (64 conexões) | 4.779 req/s | 75.269 req/s |
| Vazão, agregação sem cache (4 chamadas externas) | 120 req/s | 1.985 req/s (limitada pela latência do mock) |
| p99, agregação | 1.349 ms | 35 ms |
| RSS de pico | 68 a 73 MiB | 28 MiB |
| Eficiência (req por segundo de CPU), agregação | 121 | 1.514 |
| Paralelismo | 1 processo, 1 núcleo (asyncio + uvloop) | todos os núcleos (goroutines) |
| Escalar | mais workers do uvicorn, mas cache, breaker e idempotência em memória viram estado por processo | uma instância usa a máquina inteira |
| Código | ~2.100 linhas no pacote `hub/`; Pydantic valida o YAML e as respostas externas com pouco código | ~3.400 linhas em `internal/`; validação e JSON manuais, mais verbosos |
| Dependências | FastAPI, httpx, Pydantic, PyYAML, psycopg | `yaml.v3`, `x/sync/errgroup`, `pgx` (opcional) |
| Ponto fraco medido | o cliente `httpx` gasta de 2 a 3 ms de CPU por chamada nesta máquina; com 4 chamadas por requisição, ele domina | verbosidade; cuidado extra com corrida de dados (por isso `go test -race`) |
| Onde eu usaria | integrações de baixo volume, protótipos, times Python, quando a regra de negócio muda toda semana | gateway de alto volume, sidecar, onde memória e latência de cauda importam |

Os números são de uma máquina local com mock (ver ressalvas em [docs/benchmark.md](docs/benchmark.md)). Em produção, a latência das APIs públicas domina e a diferença de vazão encolhe; a de memória e de CPU por requisição continua.

## Como rodar

### Sem Docker (processos locais)

```bash
python -m venv .venv && .venv/bin/pip install -r python/requirements-dev.txt -r contract-tests/requirements.txt
PYTHON=.venv/bin/python scripts/local.sh up      # mock :9000, hub-py :8001, hub-go :8002
curl -s localhost:8001/empresas/12345678000195 | jq
curl -s localhost:8002/empresas/12345678000195 | jq
PYTHON=.venv/bin/python scripts/local.sh down
```

### Docker Compose (com Postgres)

```bash
docker compose up --build
# hub-py:  http://localhost:8001/docs     hub-go: http://localhost:8002/docs
```

No compose as duas versões usam `STORE=postgres` (um banco para cada) e o mock-server no lugar das APIs reais. Para apontar para as APIs públicas de verdade, basta não definir `BRASILAPI_URL`, `VIACEP_URL` e `OPENMETEO_URL`.

### Configuração (mesmos nomes nas duas versões)

| Variável | Padrão | Descrição |
|---|---|---|
| `PORT` | `8001` (py) / `8002` (go) | Porta HTTP |
| `BRASILAPI_URL` | `https://brasilapi.com.br/api` | Base da BrasilAPI |
| `VIACEP_URL` | `https://viacep.com.br/ws` | Base da ViaCEP |
| `OPENMETEO_URL` | `https://api.open-meteo.com/v1` | Base da Open-Meteo |
| `CONECTOR_TIMEOUT_MS` | `2000` | Timeout por tentativa (destinos de webhook têm `timeout_ms` próprio no `routes.yaml`) |
| `RETRY_TENTATIVAS` / `RETRY_BASE_MS` / `RETRY_MAX_MS` | `3` / `100` / `2000` | Retry com backoff exponencial e full jitter |
| `BREAKER_LIMITE_FALHAS` / `BREAKER_COOLDOWN_MS` | `5` / `30000` | Circuit breaker por conector |
| `CACHE_TTL_MS` / `CACHE_MAX_ITENS` | `300000` / `10000` | Cache de leitura em memória |
| `IDEMPOTENCIA_TTL_HORAS` | `24` | Por quanto tempo uma chave de idempotência vale |
| `STORE` / `DATABASE_URL` | `memory` / vazio | `postgres` usa `contract/schema.sql` |
| `PAINEL_WEBHOOK_SECRET` | vazio | Segredo HMAC da origem `painel-robos` (sem ele, a origem responde 500 e não processa) |
| `NOTIFY_WEBHOOK_URL` / `AUDITORIA_WEBHOOK_URL` | mock local | URLs dos destinos (expandidas no `routes.yaml`) |
| `CONTRACT_DIR` | procura `contract/` subindo a partir do cwd | Onde estão `routes.yaml`, `openapi.yaml` e `schema.sql` |

## Endpoints

| Método e rota | O que faz |
|---|---|
| `GET /empresas/{cnpj}` | Agregação CNPJ + CEP (corrida com fallback) + clima |
| `GET /cep/{cep}` | BrasilAPI e ViaCEP em paralelo; o primeiro sucesso vence |
| `GET /feriados/{ano}` | Feriados nacionais (1900 a 2199) |
| `POST /eventos/{origem}` | Recebe um evento, casa as rotas do `routes.yaml` e entrega aos destinos |
| `GET /dlq?status=pendente\|reprocessado\|todos` | Itens da dead-letter queue |
| `POST /dlq/{id}/retry` | Reentrega um item (200 reprocessado, 502 se falhar de novo, 409 se já foi) |
| `GET /status/conectores` | Estado de cada breaker (`closed`, `open`, `half-open`) |
| `POST /status/conectores/{nome}/reset` | Fecha um breaker manualmente (operação) |
| `GET /health`, `GET /metrics` | Saúde (inclui o store) e métricas Prometheus |
| `GET /docs`, `GET /openapi.yaml`, `GET /openapi.json` | Swagger e o contrato |

Leituras aceitam `Cache-Control: no-cache` para ignorar o cache. Todo erro tem o formato `{"erro": "<codigo>", "mensagem": "..."}`, e toda resposta devolve `X-Request-ID`, que também é repassado às APIs chamadas.

## Exemplo: evento do painel-robos

O `painel-robos` (projeto irmão) chama o hub quando uma execução termina. O formato vem de `painel-robos/server/src/webhook.ts`:

- body: `{"event":"run.finished","delivery_id":"...","sent_at":"...","run":{"id","robot_id","robot_nome","status","items_collected","error","started_at","finished_at","duration_ms",...}}`;
- `X-Signature`: HMAC-SHA256 em **hex puro** do body bruto, com o segredo `PAINEL_WEBHOOK_SECRET` (o hub também aceita o prefixo `sha256=`);
- `X-Delivery-Id`: igual em todas as tentativas de reentrega do painel. A origem declara `header_idempotencia: X-Delivery-Id` no `routes.yaml`, então, sem `Idempotency-Key`, esse header vira a chave de idempotência e uma reentrega do painel **não** duplica a notificação.

```bash
BODY='{"event":"run.finished","delivery_id":"d-42","sent_at":"2026-12-09T11:05:31.002Z","run":{"id":"run-42","robot_id":"rb-1","robot_nome":"Coletor Diário","status":"success","items_collected":42,"error":null,"started_at":"2026-12-09T11:00:00.000Z","finished_at":"2026-12-09T11:05:30.000Z","duration_ms":330000}}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "segredo-de-teste" -hex | awk '{print $2}')
curl -s localhost:8002/eventos/painel-robos -H "X-Signature: $SIG" -H "X-Delivery-Id: d-42" -d "$BODY" | jq
```

A rota `robos-fim-execucao-chat` transforma o evento num webhook de chat:

```yaml
- nome: robos-fim-execucao-chat
  origem: painel-robos
  evento: run.finished
  destinos: [chat-notificacoes]
  mapeamento:
    - para: text
      template: "Robô {run.robot_nome} terminou com status {run.status} ({run.items_collected} itens)"
```

O destino recebe `{"text": "Robô Coletor Diário terminou com status success (42 itens)"}`, com `Idempotency-Key: <evento_id>:<rota>:<destino>` para poder descartar duplicatas. A mesma execução também gera um registro de auditoria (com `upper`, `lower` e formatação de data) e, se `run.status` for `failed`, um alerta (rota com `filtro`). A resposta do hub lista cada entrega:

```json
{
  "evento_id": "0b6f...",
  "origem": "painel-robos",
  "evento": "run.finished",
  "entregas": [
    {"rota": "robos-fim-execucao-chat", "destino": "chat-notificacoes", "status": "entregue", "tentativas": 1, "dlq_id": null, "erro": null},
    {"rota": "robos-fim-execucao-auditoria", "destino": "auditoria", "status": "entregue", "tentativas": 1, "dlq_id": null, "erro": null}
  ]
}
```

Se o destino estiver fora do ar, a entrega esgota o retry e vai para a DLQ (`status: "dlq"`, com `dlq_id`); depois de o destino voltar, `POST /dlq/{id}/retry` reentrega o payload já mapeado.

## Decisões técnicas

- **Contrato primeiro.** O `openapi.yaml` é a fonte da verdade e é o que o Swagger das duas versões mostra (o FastAPI não gera o próprio). Os códigos de erro, os nomes de métricas, as mensagens de log e até as mensagens de erro de mapeamento são iguais nas duas versões. A suíte `contract-tests/` é black-box (só HTTP) e controla o mock por `/__admin`, então vale para qualquer implementação futura.
- **Corrida de CEP: o primeiro sucesso vence, não a primeira resposta.** Uma falha rápida só tira a fonte da disputa. A chamada perdedora é cancelada, exceto a da BrasilAPI, que é a única fonte de coordenadas para o clima. O custo é que a latência total pode esperar a BrasilAPI mesmo quando a ViaCEP venceu; a alternativa (sem clima) foi considerada pior.
- **Retry só para erro transitório** (timeout, conexão, 429, 5xx), com backoff exponencial e *full jitter*. 4xx não tem retry e não conta para o breaker (o serviço está de pé; o pedido é que está errado).
- **Retry dentro do breaker, um breaker por conector** (e um por destino de webhook). O breaker conta tentativas, não requisições, e com ele aberto a falha é imediata (0,04 ms no exemplo). No half-open passa **uma** sonda por vez; uma sonda cancelada (perdeu a corrida) libera a vaga em vez de travar o breaker.
- **Retry escrito à mão** (cerca de 30 linhas em cada linguagem) em vez de `tenacity`: a semântica precisa ser idêntica nas duas versões e testável com relógio e aleatoriedade injetados.
- **Idempotência com reserva.** A chave é reservada antes do processamento (`em_andamento`); uma requisição concorrente com a mesma chave recebe `409`, a mesma chave com outro corpo recebe `422` e, depois de concluída, a resposta original é devolvida byte a byte com `Idempotency-Replayed: true`. No Postgres a reserva é um `INSERT ... ON CONFLICT DO UPDATE ... WHERE expira_em <= now()`, atômico.
- **Assinatura antes de tudo.** HMAC comparado em tempo constante sobre o corpo bruto, antes do parse do JSON; corpo limitado a 256 KiB.
- **Store plugável, estado local onde faz sentido.** Idempotência e DLQ precisam sobreviver a restart e ser compartilhadas entre réplicas (Postgres). Cache e breaker ficam em memória de propósito: são locais por natureza e uma ida ao banco por chamada anularia o ganho.
- **Métricas sem biblioteca.** São sete séries; escrever o formato texto do Prometheus à mão (de 140 a 230 linhas) garante que as duas versões exponham exatamente o mesmo texto.
- **SSRF:** os destinos vêm do `routes.yaml` (operador), nunca do cliente; o cliente HTTP não segue redirects.

## Testes

| Suíte | Como rodar | O que cobre | Resultado local |
|---|---|---|---|
| Python unitários e de API | `cd python && pytest -q` | CNPJ (inclusive alfanumérico), mapeamento, datas, HMAC, retry, breaker, cache, idempotência (inclusive concorrente), DLQ, fallback, timeout, métricas; APIs externas simuladas com **respx** | 103 passaram |
| Go unitários e de integração | `cd go && go test -race ./...` | os mesmos temas, com `httptest` simulando as APIs e `-race` ligado | 5 pacotes ok |
| Contrato (black-box) | `scripts/local.sh contrato` ou `HUB_URL=... pytest contract-tests` | 43 cenários HTTP, rodados contra as **duas** versões | 43/43 em Python e 43/43 em Go |
| Store Postgres | `TEST_DATABASE_URL=postgres://... pytest` / `go test` | a mesma suíte do store em memória, contra Postgres | roda no CI (sem Postgres local) |

O CI (`.github/workflows/ci.yml`) tem os jobs `python` e `go` (com um Postgres de serviço para os testes do store) e o job `contract` com matriz `[python, go]`, que sobe `mock-server`, `postgres` e a implementação pelo `docker compose` e roda a suíte de contrato. O `screenshots.yml` (manual) regera as imagens deste README.

## Estrutura

```
contract/            openapi.yaml, routes.yaml e schema.sql (o contrato das duas versões)
contract-tests/      suíte black-box (pytest + httpx); HUB_URL escolhe a implementação
mock-server/         APIs falsas com modos de falha por query, header ou /__admin
python/hub/          FastAPI: conectores, consultas, eventos, resiliência, store, métricas
go/internal/         net/http: os mesmos pacotes, em Go; go/cmd/hub é o binário
bench/               gerador de carga (Go), run_bench.sh e plot.py
scripts/             local.sh (sobe tudo sem Docker), render_terminal.py, screenshot_swagger.py
docs/                imagens e benchmark.md
```

## Limitações e próximos passos

- Entrega de eventos **síncrona**: a resposta espera o retry de cada destino. Para volume alto, o próximo passo é enfileirar (outbox no Postgres) e responder `202`.
- Reentrega pela DLQ não tem trava contra dois `retry` simultâneos do mesmo item; o destino recebe `Idempotency-Key` para deduplicar.
- O mapeamento cobre `upper`, `lower`, `data` e templates; não há expressões, condicionais por campo nem listas.
- Os testes contra Postgres e o `docker compose` rodam só no CI (o ambiente onde o projeto foi escrito não tinha Docker).

## Licença

MIT
# hub-integracoes
