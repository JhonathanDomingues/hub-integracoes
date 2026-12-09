"""Métricas no formato texto do Prometheus, sem dependências.

Os nomes, rótulos e buckets são idênticos aos da versão Go (faz parte do contrato).
Escrito à mão porque são poucas séries e, assim, as duas versões expõem exatamente
o mesmo texto.
"""

from __future__ import annotations

import threading
from collections import defaultdict
from typing import Callable, Iterable

BUCKETS = (0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0)

Rotulos = tuple[tuple[str, str], ...]


def _fmt_rotulos(rotulos: Rotulos, extra: tuple[str, str] | None = None) -> str:
    itens = list(rotulos) + ([extra] if extra else [])
    if not itens:
        return ""
    corpo = ",".join(f'{k}="{_escapar(v)}"' for k, v in itens)
    return "{" + corpo + "}"


def _escapar(valor: str) -> str:
    return valor.replace("\\", "\\\\").replace("\n", "\\n").replace('"', '\\"')


def _fmt_num(valor: float) -> str:
    if valor == int(valor) and abs(valor) < 1e15:
        return str(int(valor))
    return repr(valor)


def _fmt_le(limite: float) -> str:
    return f"{limite:g}"  # 0.005, 1, 2.5 ... (mesma grafia do strconv 'g' da versão Go)


class Contador:
    def __init__(self, nome: str, ajuda: str) -> None:
        self.nome, self.ajuda = nome, ajuda
        self._valores: dict[Rotulos, float] = defaultdict(float)
        self._lock = threading.Lock()

    def inc(self, valor: float = 1, **rotulos: str) -> None:
        chave = tuple(sorted(rotulos.items()))
        with self._lock:
            self._valores[chave] += valor

    def expor(self) -> Iterable[str]:
        yield f"# HELP {self.nome} {self.ajuda}"
        yield f"# TYPE {self.nome} counter"
        with self._lock:
            for rotulos, valor in sorted(self._valores.items()):
                yield f"{self.nome}{_fmt_rotulos(rotulos)} {_fmt_num(valor)}"


class Histograma:
    def __init__(self, nome: str, ajuda: str, buckets: tuple[float, ...] = BUCKETS) -> None:
        self.nome, self.ajuda, self.buckets = nome, ajuda, buckets
        self._series: dict[Rotulos, list[float]] = {}
        self._lock = threading.Lock()

    def observar(self, valor: float, **rotulos: str) -> None:
        chave = tuple(sorted(rotulos.items()))
        with self._lock:
            serie = self._series.get(chave)
            if serie is None:
                # contagens por bucket (não cumulativas) + soma + contagem
                serie = self._series[chave] = [0.0] * (len(self.buckets) + 2)
            for i, limite in enumerate(self.buckets):
                if valor <= limite:
                    serie[i] += 1
                    break
            serie[-2] += valor
            serie[-1] += 1

    def expor(self) -> Iterable[str]:
        yield f"# HELP {self.nome} {self.ajuda}"
        yield f"# TYPE {self.nome} histogram"
        with self._lock:
            for rotulos, serie in sorted(self._series.items()):
                acumulado = 0.0
                for i, limite in enumerate(self.buckets):
                    acumulado += serie[i]
                    yield f"{self.nome}_bucket{_fmt_rotulos(rotulos, ('le', _fmt_le(limite)))} {_fmt_num(acumulado)}"
                yield f"{self.nome}_bucket{_fmt_rotulos(rotulos, ('le', '+Inf'))} {_fmt_num(serie[-1])}"
                yield f"{self.nome}_sum{_fmt_rotulos(rotulos)} {repr(round(serie[-2], 6))}"
                yield f"{self.nome}_count{_fmt_rotulos(rotulos)} {_fmt_num(serie[-1])}"


class GaugeCallback:
    """Gauge calculado na hora da coleta (ex.: estado dos circuit breakers)."""

    def __init__(self, nome: str, ajuda: str, coletar: Callable[[], dict[Rotulos, float]]) -> None:
        self.nome, self.ajuda, self.coletar = nome, ajuda, coletar

    def expor(self) -> Iterable[str]:
        yield f"# HELP {self.nome} {self.ajuda}"
        yield f"# TYPE {self.nome} gauge"
        for rotulos, valor in sorted(self.coletar().items()):
            yield f"{self.nome}{_fmt_rotulos(rotulos)} {_fmt_num(valor)}"


class Metricas:
    def __init__(self) -> None:
        self.requisicoes = Contador("hub_http_requests_total", "Requisições HTTP recebidas pelo hub.")
        self.duracao_http = Histograma(
            "hub_http_request_duration_seconds", "Latência das requisições HTTP recebidas pelo hub."
        )
        self.duracao_conector = Histograma(
            "hub_conector_duracao_segundos", "Latência de cada tentativa de chamada a um conector."
        )
        self.erros_conector = Contador("hub_conector_erros_total", "Falhas em chamadas a conectores, por motivo.")
        self.cache = Contador("hub_cache_total", "Consultas ao cache de leitura.")
        self.entregas = Contador("hub_entregas_total", "Entregas de eventos por destino e status.")
        self._gauges: list[GaugeCallback] = []

    def registrar_gauge(self, gauge: GaugeCallback) -> None:
        self._gauges.append(gauge)

    def expor(self) -> str:
        linhas: list[str] = []
        for metrica in (
            self.requisicoes,
            self.duracao_http,
            self.duracao_conector,
            self.erros_conector,
            self.cache,
            self.entregas,
            *self._gauges,
        ):
            linhas.extend(metrica.expor())
        return "\n".join(linhas) + "\n"
