#!/usr/bin/env bash
# Benchmark local: mesma rota, mesma concorrência, mesmo mock, uma implementação por vez.
#
#   PYTHON=.venv/bin/python bench/run_bench.sh
#
# Variáveis: C (concorrência, 64), D (duração, 15s), LATENCIA_MOCK_MS (10), WORKERS_MOCK (8).
# Saída: bench/resultados/resultados.jsonl; depois rode bench/plot.py.
set -euo pipefail

RAIZ="$(cd "$(dirname "$0")/.." && pwd)"
PYTHON="${PYTHON:-python3}"
GO="${GO:-go}"
C="${C:-64}"
D="${D:-15s}"
TMP="$RAIZ/.local/bench"
SAIDA="$RAIZ/bench/resultados/resultados.jsonl"
mkdir -p "$TMP" "$(dirname "$SAIDA")"
: >"$SAIDA"

MOCK="http://127.0.0.1:9100"
export BRASILAPI_URL="$MOCK/brasilapi/api" VIACEP_URL="$MOCK/viacep/ws" OPENMETEO_URL="$MOCK/openmeteo/v1"
export NOTIFY_WEBHOOK_URL="$MOCK/webhook/chat" AUDITORIA_WEBHOOK_URL="$MOCK/webhook/auditoria"
export PAINEL_WEBHOOK_SECRET=bench CONTRACT_DIR="$RAIZ/contract" LOG_LEVEL=WARN
export CONECTOR_TIMEOUT_MS=5000 BREAKER_LIMITE_FALHAS=1000

PIDS=()
encerrar() { kill "${PIDS[@]}" 2>/dev/null || true; wait 2>/dev/null || true; }
trap encerrar EXIT

esperar() { for _ in $(seq 1 60); do curl -fsS "$1" >/dev/null 2>&1 && return 0; sleep 0.5; done; return 1; }

echo "compilando..."
(cd "$RAIZ/go" && "$GO" build -o "$TMP/hub-go" ./cmd/hub)
(cd "$RAIZ/bench" && "$GO" build -o "$TMP/bench" .)

echo "subindo mock (${WORKERS_MOCK:-8} workers, latência ${LATENCIA_MOCK_MS:-10} ms)..."
(cd "$RAIZ/mock-server" && MOCK_LATENCIA_MS="${LATENCIA_MOCK_MS:-10}" exec "$PYTHON" mock_server.py --port 9100 --workers "${WORKERS_MOCK:-8}") >"$TMP/mock.log" 2>&1 &
PIDS+=($!)
esperar "$MOCK/health"

declare -A PORTA=([python]=8101 [go]=8102)
for impl in python go; do
  porta="${PORTA[$impl]}"
  if [[ $impl == python ]]; then
    (cd "$RAIZ/python" && PORT=$porta exec "$PYTHON" -m hub) >"$TMP/hub-$impl.log" 2>&1 &
  else
    (PORT=$porta exec "$TMP/hub-go") >"$TMP/hub-$impl.log" 2>&1 &
  fi
  pid=$!
  PIDS+=($pid)
  esperar "http://127.0.0.1:$porta/health"
  sleep 1

  echo "== $impl (pid $pid)"
  # A: leitura em cache (custo do próprio hub: roteamento, middleware, JSON)
  "$TMP/bench" -nome "$impl" -cenario cache -c "$C" -d "$D" -pid "$pid" -saida "$SAIDA" \
    -url "http://127.0.0.1:$porta/cep/01310100"
  # B: agregação sem cache (4 chamadas externas por requisição, com corrida e fan-out)
  "$TMP/bench" -nome "$impl" -cenario agregacao -c "$C" -d "$D" -pid "$pid" -saida "$SAIDA" \
    -H "Cache-Control: no-cache" -url "http://127.0.0.1:$porta/empresas/12345678000195"

  kill "$pid"; wait "$pid" 2>/dev/null || true
done
echo "resultados em $SAIDA"
