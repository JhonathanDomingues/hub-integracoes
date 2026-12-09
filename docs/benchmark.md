# Benchmark: Python × Go

> Arquivo gerado por `bench/plot.py` a partir de `bench/resultados/resultados.jsonl`
> (edite `docs/benchmark.template.md`, não este). Execução de 2026-12-09.

![Benchmark](benchmark.png)

## Resultados

| Cenário | Implementação | req/s | p50 (ms) | p95 (ms) | p99 (ms) | erros | RSS ocioso (MiB) | RSS pico (MiB) | CPU usada (s) | req por s de CPU |
|---|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| cache | python | 4.779 | 13,16 | 14,26 | 15,74 | 0 | 64,8 | 67,6 | 14,3 | 4.999 |
| cache | go | 75.269 | 0,42 | 2,81 | 4,12 | 0 | 12,4 | 27,8 | 108,9 | 10.388 |
| agregação | python | 120 | 473,76 | 1.086,31 | 1.348,60 | 0 | 67,6 | 73,0 | 14,8 | 121 |
| agregação | go | 1.985 | 32,20 | 33,78 | 34,62 | 0 | 23,2 | 28,3 | 19,7 | 1.514 |

- **req/s**: requisições com status 200 concluídas na janela medida, dividido pela duração.
- **p50/p95/p99**: percentis da latência vista pelo cliente (inclui a fila no servidor).
- **RSS**: memória residente do processo do hub, lida de `/proc/PID/status` (`VmRSS`) antes da carga
  (ocioso, depois de subir) e a cada 100 ms durante a medição (pico).
- **CPU usada**: `utime + stime` do processo do hub (`/proc/PID/stat`) durante a medição. "req por s de CPU"
  é a eficiência: quantas requisições cada segundo de CPU entregou.

## Metodologia

| Item | Valor |
|---|---|
| Máquina | AMD Ryzen 7 5700X 8-Core Processor, 16 threads lógicas, Linux |
| Python | Python 3.14.10, 1 processo uvicorn (uvloop), store em memória |
| Go | go version go1.27.5 linux/amd64, 1 processo, `GOMAXPROCS` padrão (todas as threads) |
| Gerador de carga | `bench/` (Go, só stdlib): 64 conexões, 3 s de aquecimento, 15 s medidos |
| Mock | `mock-server` com 8 workers uvicorn e 10 ms de latência artificial por chamada |
| Cenário `cache` | `GET /cep/01310100`; depois do aquecimento, sempre acerto de cache. Mede o custo do próprio hub (roteamento, middleware, logs, métricas, JSON) |
| Cenário `agregação` | `GET /empresas/12345678000195` com `Cache-Control: no-cache`: CNPJ, depois corrida BrasilAPI × ViaCEP e clima, 4 chamadas externas por requisição |

As duas versões rodaram uma de cada vez, contra o mesmo mock, com a mesma configuração
(`CONECTOR_TIMEOUT_MS=5000`, breaker com limite alto para não interferir, `LOG_LEVEL=WARN`).
Reproduza com `PYTHON=.venv/bin/python bench/run_bench.sh && python bench/plot.py`.

## Como ler (e ressalvas honestas)

- **É um ambiente local, com mock.** Gerador, mock e hub disputam a mesma CPU. Em produção a latência
  das APIs públicas (dezenas a centenas de ms) domina e a diferença de vazão entre as versões encolhe;
  a de memória e CPU por requisição continua.
- **No cenário `agregação` a versão Go fica presa à latência do mock**, não à CPU: são três saltos
  sequenciais de 10 ms (CNPJ, CEP, clima), então 64 conexões / ~32 ms ≈ 2 mil req/s
  (lei de Little). Com um mock mais rápido ela iria além.
- **A versão Python fica presa à CPU de um único processo.** O custo dominante é o cliente HTTP:
  medido isoladamente nesta máquina, o `httpx.AsyncClient` gasta de 2 a 3 ms de CPU por chamada, e a
  agregação faz 4. Mais workers do uvicorn escalariam a vazão, mas cada processo teria seu próprio
  cache, breaker e idempotência em memória (por isso o benchmark usa 1 processo nas duas versões).
- **Go usa todos os núcleos; Python, um.** Por isso a coluna "req por s de CPU" é mais justa que req/s
  para comparar eficiência.
- **Não houve tuning**: sem `orjson`, sem `GOGC`, sem pool de conexões ajustado além do básico.
- Um único ciclo de medição; variação entre execuções na casa de ±10% é esperada.
