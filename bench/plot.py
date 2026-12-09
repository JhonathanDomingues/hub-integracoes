"""Gera docs/benchmark.png e docs/benchmark.md a partir de bench/resultados/resultados.jsonl.

    python bench/plot.py
"""

from __future__ import annotations

import json
import os
import platform
import subprocess
from datetime import date
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

RAIZ = Path(__file__).resolve().parents[1]
ENTRADA = RAIZ / "bench" / "resultados" / "resultados.jsonl"
DOCS = RAIZ / "docs"

CORES = {"python": "#257de0", "go": "#f47230"}  # paleta categórica validada (2 séries)
NOMES = {"python": "Python (FastAPI)", "go": "Go (net/http)"}
CENARIOS = {
    "cache": "Leitura em cache\nGET /cep/{cep}",
    "agregacao": "Agregação sem cache\nGET /empresas/{cnpj}, 4 chamadas externas por requisição",
}
TEXTO, TEXTO_2, GRADE = "#191919", "#666666", "#e6e6e6"


def carregar() -> dict[tuple[str, str], dict]:
    linhas = [json.loads(l) for l in ENTRADA.read_text().splitlines() if l.strip()]
    return {(r["cenario"], r["nome"]): r for r in linhas}


def fmt(v: float) -> str:
    return br(v, 0 if v >= 10 else 1)


def barras(ax, valores: dict[str, float], titulo: str, unidade: str) -> None:
    impls = ["python", "go"]
    xs = range(len(impls))
    alturas = [valores[i] for i in impls]
    ax.bar(xs, alturas, width=0.6, color=[CORES[i] for i in impls], edgecolor="white", linewidth=2)
    teto = max(alturas) * 1.22
    ax.set_ylim(0, teto)
    for x, v in zip(xs, alturas):
        ax.text(x, v + teto * 0.02, f"{fmt(v)} {unidade}".strip(), ha="center", va="bottom", fontsize=10, color=TEXTO)
    ax.set_xticks(list(xs), [NOMES[i].split(" ")[0] for i in impls], fontsize=10, color=TEXTO)
    ax.set_title(titulo, fontsize=10.5, color=TEXTO, loc="left", pad=8)
    ax.tick_params(axis="y", labelsize=8.5, colors=TEXTO_2, length=0)
    ax.tick_params(axis="x", length=0)
    ax.grid(axis="y", color=GRADE, linewidth=0.8)
    ax.set_axisbelow(True)
    for lado in ("top", "right", "left"):
        ax.spines[lado].set_visible(False)
    ax.spines["bottom"].set_color("#bbbbbb")


def grafico(dados) -> None:
    concorrencia = next(iter(dados.values()))["concorrencia"]
    fig = plt.figure(figsize=(14, 8.6), dpi=150, facecolor="white")
    topo, *linhas, rodape = fig.subfigures(4, 1, height_ratios=[0.07, 1, 1, 0.04])
    topo.text(
        0.015, 0.3, f"hub-integracoes: Python × Go (mesma rota, mesmo mock, {concorrencia} conexões simultâneas)",
        fontsize=13.5, color=TEXTO, ha="left", va="center",
    )
    for sub, (cenario, rotulo) in zip(linhas, CENARIOS.items()):
        sub.set_facecolor("white")
        sub.suptitle(rotulo.replace("\n", ": "), fontsize=11.5, color=TEXTO, fontweight="bold", x=0.015, ha="left", y=0.97)
        eixos = sub.subplots(1, 4)
        r = {impl: dados[(cenario, impl)] for impl in ("python", "go")}
        barras(eixos[0], {k: v["req_por_seg"] for k, v in r.items()}, "Vazão (req/s, maior é melhor)", "")
        barras(eixos[1], {k: v["p50_ms"] for k, v in r.items()}, "Latência p50 (ms)", "ms")
        barras(eixos[2], {k: v["p99_ms"] for k, v in r.items()}, "Latência p99 (ms)", "ms")
        barras(eixos[3], {k: v["rss_pico_mib"] for k, v in r.items()}, "Memória RSS de pico (MiB)", "MiB")
        sub.subplots_adjust(left=0.05, right=0.99, top=0.80, bottom=0.10, wspace=0.28)
    rodape.text(
        0.015, 0.3,
        "Medição local: um processo por implementação; mock na mesma máquina, com 10 ms de latência por chamada. "
        "Não é número de produção (ver docs/benchmark.md).",
        fontsize=8.5, color=TEXTO_2,
    )
    DOCS.mkdir(exist_ok=True)
    fig.savefig(DOCS / "benchmark.png", facecolor="white")


def cpu() -> str:
    try:
        for linha in Path("/proc/cpuinfo").read_text().splitlines():
            if linha.startswith("model name"):
                return linha.split(":", 1)[1].strip()
    except OSError:
        pass
    return platform.processor() or "desconhecida"


def versao(cmd: list[str]) -> str:
    try:
        return subprocess.run(cmd, capture_output=True, text=True, timeout=10).stdout.strip().splitlines()[0]
    except Exception:
        return "?"


ROTULO_CURTO = {"cache": "cache", "agregacao": "agregação"}


def br(v: float, casas: int = 0) -> str:
    """Número no formato brasileiro: 75.269 e 0,42."""
    texto = f"{v:,.{casas}f}"
    return texto.replace(",", "X").replace(".", ",").replace("X", ".")


def tabela(dados) -> str:
    linhas = [
        "| Cenário | Implementação | req/s | p50 (ms) | p95 (ms) | p99 (ms) | erros | RSS ocioso (MiB) | RSS pico (MiB) | CPU usada (s) | req por s de CPU |",
        "|---|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|",
    ]
    for cenario in CENARIOS:
        for impl in ("python", "go"):
            r = dados[(cenario, impl)]
            linhas.append(
                f"| {ROTULO_CURTO[cenario]} | {impl} | {br(r['req_por_seg'])} | {br(r['p50_ms'], 2)} | "
                f"{br(r['p95_ms'], 2)} | {br(r['p99_ms'], 2)} | {r['erros']} | {br(r['rss_ocioso_mib'], 1)} | "
                f"{br(r['rss_pico_mib'], 1)} | {br(r['cpu_segundos'], 1)} | {br(r['req_por_cpu_seg'])} |"
            )
    return "\n".join(linhas)


def main() -> None:
    dados = carregar()
    grafico(dados)
    exemplo = next(iter(dados.values()))
    md = (DOCS / "benchmark.template.md").read_text(encoding="utf-8")
    md = md.format(
        data=date.today().isoformat(),
        tabela=tabela(dados),
        cpu=cpu(),
        nucleos=len([l for l in Path("/proc/cpuinfo").read_text().splitlines() if l.startswith("processor")]),
        python=versao([os.environ.get("PYTHON", "python3"), "--version"]),
        go=versao(["go", "version"]),
        concorrencia=exemplo["concorrencia"],
        duracao=round(exemplo["duracao_s"]),
    )
    (DOCS / "benchmark.md").write_text(md, encoding="utf-8")
    print("gerados docs/benchmark.png e docs/benchmark.md")


if __name__ == "__main__":
    main()
