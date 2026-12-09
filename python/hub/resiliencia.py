"""Primitivas de confiabilidade: erro classificado, retry, circuit breaker e cache TTL.

As regras são as mesmas da versão Go (``go/internal/resiliencia``):

- **Transitório** (vale retry e conta para o breaker): timeout, erro de conexão,
  HTTP 429 e 5xx.
- **Permanente**: outros 4xx, resposta inválida e breaker aberto.
- **Retry**: até N tentativas, backoff exponencial com *full jitter*
  (``espera = aleatório(0, min(máx, base * 2^i))``).
- **Breaker**: abre após ``limite`` falhas transitórias consecutivas; depois do
  cooldown deixa passar uma única sonda (half-open); sucesso fecha, falha reabre.
"""

from __future__ import annotations

import asyncio
import random
import time
from collections import OrderedDict
from datetime import datetime, timezone
from typing import Any, Awaitable, Callable, TypeVar

T = TypeVar("T")

FECHADO, ABERTO, MEIO_ABERTO = "closed", "open", "half-open"
_VALOR_ESTADO = {FECHADO: 0, MEIO_ABERTO: 1, ABERTO: 2}


class FalhaConector(Exception):
    """Falha ao chamar um serviço externo, já classificada."""

    def __init__(self, motivo: str, *, transitoria: bool, status: int | None = None) -> None:
        super().__init__(motivo)
        self.motivo = motivo
        self.transitoria = transitoria
        self.status = status
        self.tentativas = 0

    @classmethod
    def de_status(cls, status: int) -> "FalhaConector":
        return cls(f"http_{status}", transitoria=status == 429 or status >= 500, status=status)


class CircuitoAberto(FalhaConector):
    def __init__(self, segundos_restantes: float) -> None:
        super().__init__("circuito_aberto", transitoria=False)
        self.segundos_restantes = segundos_restantes


# --------------------------------------------------------------------------- retry


async def com_retry(
    operacao: Callable[[], Awaitable[T]],
    *,
    tentativas: int,
    base_s: float,
    max_s: float,
    dormir: Callable[[float], Awaitable[Any]] = asyncio.sleep,
    aleatorio: Callable[[], float] = random.random,
) -> tuple[T, int]:
    """Executa ``operacao`` com retry; devolve (resultado, tentativas usadas).

    Em caso de falha final, a exceção sai com o atributo ``tentativas`` preenchido.
    """
    for i in range(tentativas):
        try:
            return await operacao(), i + 1
        except FalhaConector as erro:
            erro.tentativas = i + 1
            if not erro.transitoria or i == tentativas - 1:
                raise
            await dormir(aleatorio() * min(max_s, base_s * (2**i)))
    raise AssertionError("inalcançável")  # pragma: no cover


# --------------------------------------------------------------------------- breaker


class CircuitBreaker:
    def __init__(
        self,
        nome: str,
        limite_falhas: int,
        cooldown_s: float,
        *,
        relogio: Callable[[], float] = time.monotonic,
        ao_mudar: Callable[[str, str, str, int], None] | None = None,
    ) -> None:
        self.nome = nome
        self.limite_falhas = limite_falhas
        self.cooldown_s = cooldown_s
        self._relogio = relogio
        self._ao_mudar = ao_mudar
        self._estado = FECHADO
        self._falhas = 0
        self._aberto_ate = 0.0  # relógio monotônico
        self._aberto_ate_parede: datetime | None = None
        self._sonda_em_andamento = False

    # ---- consulta

    @property
    def estado(self) -> str:
        if self._estado == ABERTO and self._relogio() >= self._aberto_ate:
            return MEIO_ABERTO  # pronto para a próxima sonda
        return self._estado

    def segundos_restantes(self) -> float:
        return max(0.0, self._aberto_ate - self._relogio())

    def snapshot(self) -> dict[str, Any]:
        estado = self.estado
        return {
            "nome": self.nome,
            "estado": estado,
            "falhas_consecutivas": self._falhas,
            "limite_falhas": self.limite_falhas,
            "cooldown_ms": int(self.cooldown_s * 1000),
            "aberto_ate": (
                self._aberto_ate_parede.isoformat().replace("+00:00", "Z")
                if estado == ABERTO and self._aberto_ate_parede
                else None
            ),
        }

    def valor_metrica(self) -> int:
        return _VALOR_ESTADO[self.estado]

    # ---- ciclo de vida de uma chamada

    def permitir(self) -> None:
        """Levanta CircuitoAberto se a chamada não deve sair."""
        if self._estado == FECHADO:
            return
        if self._estado == ABERTO:
            if self._relogio() < self._aberto_ate:
                raise CircuitoAberto(self.segundos_restantes())
            self._mudar(MEIO_ABERTO)
        # meio-aberto: só uma sonda por vez
        if self._sonda_em_andamento:
            raise CircuitoAberto(0.0)
        self._sonda_em_andamento = True

    def sucesso(self) -> None:
        self._sonda_em_andamento = False
        self._falhas = 0
        if self._estado != FECHADO:
            self._mudar(FECHADO)

    def falha(self) -> None:
        self._sonda_em_andamento = False
        self._falhas += 1
        if self._estado == MEIO_ABERTO or self._falhas >= self.limite_falhas:
            self._abrir()

    def liberar(self) -> None:
        """Chamada cancelada sem veredito (ex.: perdeu a corrida): libera a sonda."""
        self._sonda_em_andamento = False

    def reset(self) -> None:
        self._sonda_em_andamento = False
        self._falhas = 0
        if self._estado != FECHADO:
            self._mudar(FECHADO)

    def _abrir(self) -> None:
        self._aberto_ate = self._relogio() + self.cooldown_s
        self._aberto_ate_parede = datetime.fromtimestamp(time.time() + self.cooldown_s, timezone.utc)
        self._mudar(ABERTO)

    def _mudar(self, novo: str) -> None:
        anterior, self._estado = self._estado, novo
        if self._ao_mudar and anterior != novo:
            self._ao_mudar(self.nome, anterior, novo, self._falhas)


# --------------------------------------------------------------------------- cache


class CacheTTL:
    """Cache em memória com expiração e limite de itens (descarta o mais antigo)."""

    def __init__(self, ttl_s: float, max_itens: int, *, relogio: Callable[[], float] = time.monotonic) -> None:
        self.ttl_s = ttl_s
        self.max_itens = max_itens
        self._relogio = relogio
        self._itens: OrderedDict[str, tuple[float, Any]] = OrderedDict()

    def obter(self, chave: str) -> Any | None:
        item = self._itens.get(chave)
        if item is None:
            return None
        expira, valor = item
        if self._relogio() >= expira:
            del self._itens[chave]
            return None
        return valor

    def guardar(self, chave: str, valor: Any) -> None:
        if self.ttl_s <= 0 or self.max_itens <= 0:
            return
        self._itens.pop(chave, None)
        while len(self._itens) >= self.max_itens:
            self._itens.popitem(last=False)
        self._itens[chave] = (self._relogio() + self.ttl_s, valor)
