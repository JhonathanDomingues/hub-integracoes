#!/usr/bin/env bash
# Sobe (ou derruba) mock-server, hub Python e hub Go como processos locais, sem Docker.
#
#   scripts/local.sh up          # mock :9000, hub-py :8001, hub-go :8002
#   scripts/local.sh down
#   scripts/local.sh contrato    # up + roda contract-tests contra as duas versões
#
# Variáveis: PYTHON (interpretador com requirements instalados), GO (binário do Go).
set -euo pipefail

RAIZ="$(cd "$(dirname "$0")/.." && pwd)"
ESTADO="$RAIZ/.local"
PYTHON="${PYTHON:-python3}"
GO="${GO:-go}"
mkdir -p "$ESTADO"

export MOCK_URL="http://127.0.0.1:9000"
export BRASILAPI_URL="$MOCK_URL/brasilapi/api"
export VIACEP_URL="$MOCK_URL/viacep/ws"
export OPENMETEO_URL="$MOCK_URL/openmeteo/v1"
export NOTIFY_WEBHOOK_URL="$MOCK_URL/webhook/chat"
export AUDITORIA_WEBHOOK_URL="$MOCK_URL/webhook/auditoria"
export PAINEL_WEBHOOK_SECRET="${PAINEL_WEBHOOK_SECRET:-segredo-de-teste}"
export CONECTOR_TIMEOUT_MS="${CONECTOR_TIMEOUT_MS:-1000}"
export BREAKER_COOLDOWN_MS="${BREAKER_COOLDOWN_MS:-2000}"
export CONTRACT_DIR="$RAIZ/contract"

esperar() { # url
  for _ in $(seq 1 60); do
    curl -fsS "$1" >/dev/null 2>&1 && return 0
    sleep 0.5
  done
  echo "timeout esperando $1" >&2
  return 1
}

iniciar() { # nome comando...
  local nome="$1"; shift
  "$@" >"$ESTADO/$nome.log" 2>&1 &
  echo $! >"$ESTADO/$nome.pid"
}

up() {
  down >/dev/null 2>&1 || true
  (cd "$RAIZ/mock-server" && iniciar mock "$PYTHON" mock_server.py --port 9000)
  (cd "$RAIZ/go" && "$GO" build -o "$ESTADO/hub-go" ./cmd/hub)
  (cd "$RAIZ/python" && PORT=8001 iniciar hub-py "$PYTHON" -m hub)
  (PORT=8002 iniciar hub-go "$ESTADO/hub-go")
  esperar "$MOCK_URL/health"
  esperar "http://127.0.0.1:8001/health"
  esperar "http://127.0.0.1:8002/health"
  echo "mock :9000 | hub-py :8001 | hub-go :8002 (logs em .local/)"
}

down() {
  for nome in hub-py hub-go mock; do
    if [[ -f "$ESTADO/$nome.pid" ]]; then
      kill "$(cat "$ESTADO/$nome.pid")" 2>/dev/null || true
      rm -f "$ESTADO/$nome.pid"
    fi
  done
}

contrato() {
  up
  local status=0
  for alvo in "python=8001" "go=8002"; do
    echo "== contract-tests contra ${alvo%%=*}"
    HUB_URL="http://127.0.0.1:${alvo##*=}" "$PYTHON" -m pytest -q "$RAIZ/contract-tests" || status=1
  done
  down
  return $status
}

"${1:-up}"
