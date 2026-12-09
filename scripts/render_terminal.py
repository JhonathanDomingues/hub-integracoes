"""Gera os SVGs de terminal do README a partir de execuções reais.

Pré-requisito: mock e hubs no ar (scripts/local.sh up), com os logs em .local/.

    python scripts/render_terminal.py

Saída: docs/terminal-empresa.svg, docs/terminal-breaker.svg e docs/terminal-metrics.svg.
Requer: rich.
"""

from __future__ import annotations

import json
import os
import subprocess
import time
from pathlib import Path

from rich.console import Console
from rich.syntax import Syntax
from rich.text import Text

RAIZ = Path(__file__).resolve().parents[1]
DOCS = RAIZ / "docs"
MOCK = os.getenv("MOCK_URL", "http://127.0.0.1:9000")
HUB_PY = os.getenv("HUB_PY_URL", "http://127.0.0.1:8001")
HUB_GO = os.getenv("HUB_GO_URL", "http://127.0.0.1:8002")
LOG_GO = RAIZ / ".local" / "hub-go.log"
TEMA = "monokai"


def sh(cmd: list[str]) -> str:
    return subprocess.run(cmd, capture_output=True, text=True, check=True).stdout


def curl(*args: str) -> str:
    return sh(["curl", "-s", *args])


def admin(servico: str, modo: str) -> None:
    curl("-X", "POST", f"{MOCK}/__admin/modo", "-H", "content-type: application/json",
         "-d", json.dumps({"servico": servico, "modo": modo}))


def console() -> Console:
    return Console(record=True, width=112, force_terminal=True, color_system="truecolor")


def prompt(c: Console, comando: str) -> None:
    c.print(Text("$ ", style="bold green") + Text(comando, style="bold"))


def salvar(c: Console, nome: str, titulo: str) -> None:
    DOCS.mkdir(exist_ok=True)
    c.save_svg(str(DOCS / nome), title=titulo)
    print(f"docs/{nome}")


def empresa() -> None:
    c = console()
    comando = f"curl -s {HUB_PY}/empresas/12.345.678000195 -H 'Cache-Control: no-cache' | jq"
    prompt(c, comando.replace("http://127.0.0.1", "localhost"))
    corpo = curl(f"{HUB_PY}/empresas/12.345.678000195", "-H", "Cache-Control: no-cache")
    c.print(Syntax(json.dumps(json.loads(corpo), ensure_ascii=False, indent=2), "json", theme=TEMA, background_color="default"))
    salvar(c, "terminal-empresa.svg", "GET /empresas/{cnpj}: agregação de BrasilAPI, ViaCEP e Open-Meteo")


def breaker() -> None:
    c = console()
    curl("-X", "POST", f"{MOCK}/__admin/reset")
    curl("-X", "POST", f"{HUB_GO}/status/conectores/brasilapi/reset")
    inicio = LOG_GO.stat().st_size if LOG_GO.exists() else 0

    prompt(c, f"curl -s -X POST localhost:9000/__admin/modo -d '{{\"servico\":\"brasilapi-cnpj\",\"modo\":\"500\"}}'")
    admin("brasilapi-cnpj", "500")
    c.print(Text("# mock da BrasilAPI CNPJ agora responde 500", style="dim"))
    prompt(c, "for i in 1 2 3; do curl -s -o /dev/null -w '%{http_code} %{time_total}s\\n' "
              "localhost:8002/empresas/12345678000195 -H 'Cache-Control: no-cache'; done")
    for _ in range(3):
        c.print(curl("-o", "/dev/null", "-w", "%{http_code} %{time_total}s",
                     f"{HUB_GO}/empresas/12345678000195", "-H", "Cache-Control: no-cache"))
    time.sleep(0.3)

    prompt(c, "grep 'circuit breaker\\|\"status\":503' .local/hub-go.log | jq -c '{level,msg,conector,de,para,"
              "falhas_consecutivas,status,duracao_ms} | del(..|nulls)'")
    linhas = LOG_GO.read_text(encoding="utf-8")[inicio:].splitlines()
    for linha in linhas:
        try:
            log = json.loads(linha)
        except ValueError:
            continue
        if "circuit breaker" in log.get("msg", "") or log.get("status") == 503:
            campos = {k: log[k] for k in ("level", "msg", "conector", "de", "para", "falhas_consecutivas", "status", "duracao_ms") if k in log}
            estilo = "bold yellow" if log.get("level") == "WARN" else ""
            c.print(Text(json.dumps(campos, ensure_ascii=False, separators=(",", ":")), style=estilo))

    prompt(c, "curl -s localhost:8002/empresas/12345678000195 -H 'Cache-Control: no-cache' -i | grep -i 'retry-after\\|erro'")
    resposta = sh(["curl", "-s", "-i", f"{HUB_GO}/empresas/12345678000195", "-H", "Cache-Control: no-cache"])
    for linha in resposta.splitlines():
        if linha.lower().startswith(("http/", "retry-after")) or linha.startswith("{"):
            c.print(Text(linha))
    prompt(c, "curl -s localhost:8002/status/conectores | jq '.conectores[] | select(.nome==\"brasilapi\")'")
    status = json.loads(curl(f"{HUB_GO}/status/conectores"))
    brasilapi = next(x for x in status["conectores"] if x["nome"] == "brasilapi")
    c.print(Syntax(json.dumps(brasilapi, indent=2), "json", theme=TEMA, background_color="default"))

    salvar(c, "terminal-breaker.svg", "Circuit breaker abrindo com o mock em modo 500 (versão Go)")


def metricas() -> None:
    c = console()
    prompt(c, "curl -s localhost:8002/metrics   # trecho: linhas de /empresas, do conector brasilapi e dos breakers")
    texto = curl(f"{HUB_GO}/metrics")
    mostradas = 0
    for linha in texto.splitlines():
        relevante = any(m in linha for m in (
            "# TYPE hub_http_requests_total", "# TYPE hub_conector_duracao_segundos", "# TYPE hub_circuit_breaker_estado",
            "# TYPE hub_conector_erros_total",
        )) or (
            ("hub_http_requests_total" in linha and "/empresas" in linha)
            or ("hub_conector_duracao_segundos_bucket" in linha and 'conector="brasilapi"' in linha
                and any(f'le="{b}"' in linha for b in ("0.005", "0.025", "0.1", "1", "+Inf")))
            or ("hub_conector_duracao_segundos_count" in linha and "brasilapi" in linha)
            or ("hub_conector_erros_total" in linha and "brasilapi" in linha)
            or ("hub_circuit_breaker_estado" in linha and not linha.startswith("#"))
        )
        if relevante and mostradas < 40:
            estilo = "dim" if linha.startswith("#") else ""
            c.print(Text(linha, style=estilo))
            mostradas += 1
    salvar(c, "terminal-metrics.svg", "Trecho de /metrics (formato texto do Prometheus)")


def limpar() -> None:
    curl("-X", "POST", f"{MOCK}/__admin/reset")
    curl("-X", "POST", f"{HUB_GO}/status/conectores/brasilapi/reset")


if __name__ == "__main__":
    empresa()
    breaker()
    metricas()  # ainda com o breaker aberto, para a métrica mostrar o estado 2
    limpar()
