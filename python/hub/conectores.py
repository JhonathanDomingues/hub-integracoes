"""Conectores HTTP plugáveis: BrasilAPI, ViaCEP, Open-Meteo e webhook genérico.

Todos passam pelo mesmo ``ConectorHTTP``, que aplica, nesta ordem:
cache (só GET) -> retry -> circuit breaker -> timeout -> métricas.
Cada conector tem sua base_url (configurável) e seu próprio breaker.
"""

from __future__ import annotations

import asyncio
import time
from dataclasses import dataclass
from typing import Any

import httpx
from pydantic import BaseModel, ConfigDict, ValidationError, field_validator

from .config import Config
from .logs import request_id_var
from .metricas import Metricas
from .resiliencia import CacheTTL, CircuitBreaker, FalhaConector, com_retry

USER_AGENT = "hub-integracoes/1.0 (+python)"


@dataclass(frozen=True)
class Resposta:
    status: int  # 200 ou 404
    dados: Any


@dataclass(frozen=True)
class PoliticaRetry:
    tentativas: int
    base_s: float
    max_s: float


class ConectorHTTP:
    def __init__(
        self,
        nome: str,
        base_url: str,
        *,
        cliente: httpx.AsyncClient,
        timeout_s: float,
        breaker: CircuitBreaker,
        retry: PoliticaRetry,
        metricas: Metricas,
        cache: CacheTTL | None = None,
    ) -> None:
        self.nome = nome
        self.base_url = base_url
        self.cliente = cliente
        self.timeout_s = timeout_s
        self.breaker = breaker
        self.retry = retry
        self.metricas = metricas
        self.cache = cache

    def _headers(self) -> dict[str, str]:
        headers = {"User-Agent": USER_AGENT, "Accept": "application/json"}
        if rid := request_id_var.get():
            headers["X-Request-ID"] = rid
        return headers

    async def _tentativa(self, metodo: str, url: str, **kwargs: Any) -> httpx.Response:
        self.breaker.permitir()
        inicio = time.perf_counter()
        try:
            resposta = await self.cliente.request(
                metodo, url, timeout=self.timeout_s, headers={**self._headers(), **kwargs.pop("headers", {})}, **kwargs
            )
        except asyncio.CancelledError:
            self.breaker.liberar()
            raise
        except httpx.TimeoutException:
            erro = FalhaConector("timeout", transitoria=True)
        except httpx.TransportError:
            erro = FalhaConector("conexao", transitoria=True)
        else:
            erro = None
            if resposta.status_code >= 400 and not (metodo == "GET" and resposta.status_code == 404):
                erro = FalhaConector.de_status(resposta.status_code)
        finally:
            self.metricas.duracao_conector.observar(time.perf_counter() - inicio, conector=self.nome)

        if erro is not None:
            self.metricas.erros_conector.inc(conector=self.nome, motivo=erro.motivo)
            if erro.transitoria:
                self.breaker.falha()
            else:
                self.breaker.sucesso()  # 4xx: o serviço está de pé, o problema é o pedido
            raise erro
        self.breaker.sucesso()
        return resposta

    async def _executar(self, metodo: str, url: str, **kwargs: Any) -> tuple[httpx.Response, int]:
        try:
            return await com_retry(
                lambda: self._tentativa(metodo, url, **dict(kwargs)),
                tentativas=self.retry.tentativas,
                base_s=self.retry.base_s,
                max_s=self.retry.max_s,
            )
        except FalhaConector as erro:
            if erro.motivo == "circuito_aberto":
                self.metricas.erros_conector.inc(conector=self.nome, motivo=erro.motivo)
            raise

    async def get_json(self, caminho: str, params: dict[str, str] | None = None, *, ler_cache: bool = True) -> Resposta:
        """GET com cache. 200 e 404 são respostas; o resto vira FalhaConector."""
        url = f"{self.base_url}{caminho}"
        chave = str(httpx.URL(url, params=params))
        if self.cache is not None and ler_cache:
            if (guardado := self.cache.obter(chave)) is not None:
                self.metricas.cache.inc(resultado="hit")
                return guardado
            self.metricas.cache.inc(resultado="miss")
        resposta, _ = await self._executar("GET", url, params=params)
        try:
            dados = resposta.json()
        except ValueError as exc:
            raise FalhaConector("resposta_invalida", transitoria=False) from exc
        resultado = Resposta(resposta.status_code, dados)
        if self.cache is not None and resposta.status_code == 200:
            self.cache.guardar(chave, resultado)
        return resultado

    def em_cache(self, caminho: str, params: dict[str, str] | None = None) -> Resposta | None:
        if self.cache is None:
            return None
        return self.cache.obter(str(httpx.URL(f"{self.base_url}{caminho}", params=params)))

    async def post_json(self, url: str, corpo: Any, headers: dict[str, str]) -> int:
        """POST JSON com retry; devolve o número de tentativas usadas."""
        _, tentativas = await self._executar("POST", url, json=corpo, headers=headers)
        return tentativas


# --------------------------------------------------------------------------- modelos externos


class _Externo(BaseModel):
    model_config = ConfigDict(extra="ignore")


class BrasilApiCnpj(_Externo):
    cnpj: str
    razao_social: str
    nome_fantasia: str | None = None
    descricao_situacao_cadastral: str | None = None
    descricao_tipo_de_logradouro: str | None = None
    logradouro: str | None = None
    numero: str | None = None
    complemento: str | None = None
    bairro: str | None = None
    cep: str | None = None
    municipio: str | None = None
    uf: str | None = None

    @field_validator("cep", "numero", mode="before")
    @classmethod
    def _como_texto(cls, valor: Any) -> Any:
        return None if valor is None else str(valor)


class BrasilApiCep(_Externo):
    cep: str
    state: str | None = None
    city: str | None = None
    neighborhood: str | None = None
    street: str | None = None
    location: dict[str, Any] | None = None


class ViaCep(_Externo):
    cep: str | None = None
    logradouro: str | None = None
    bairro: str | None = None
    localidade: str | None = None
    uf: str | None = None
    erro: bool | str | None = None


class OpenMeteoAtual(_Externo):
    time: str
    temperature_2m: float
    wind_speed_10m: float
    weather_code: int


def validar_modelo(modelo: type[BaseModel], dados: Any) -> Any:
    try:
        return modelo.model_validate(dados)
    except ValidationError as exc:
        raise FalhaConector("resposta_invalida", transitoria=False) from exc


# --------------------------------------------------------------------------- registro


class Conectores:
    """Cria e guarda os conectores e seus breakers (um por conector/destino)."""

    def __init__(self, cfg: Config, cliente: httpx.AsyncClient, metricas: Metricas, ao_mudar_breaker) -> None:
        self.cfg = cfg
        self.cliente = cliente
        self.metricas = metricas
        self._ao_mudar = ao_mudar_breaker
        self.cache = CacheTTL(cfg.cache_ttl_ms / 1000, cfg.cache_max_itens)
        self.retry = PoliticaRetry(cfg.retry_tentativas, cfg.retry_base_ms / 1000, cfg.retry_max_ms / 1000)
        self.todos: dict[str, ConectorHTTP] = {}
        self.brasilapi = self._criar("brasilapi", cfg.brasilapi_url)
        self.viacep = self._criar("viacep", cfg.viacep_url)
        self.openmeteo = self._criar("open-meteo", cfg.openmeteo_url)

    def _criar(self, nome: str, base_url: str, timeout_ms: int | None = None, cache: bool = True) -> ConectorHTTP:
        conector = ConectorHTTP(
            nome,
            base_url,
            cliente=self.cliente,
            timeout_s=(timeout_ms or self.cfg.timeout_ms) / 1000,
            breaker=CircuitBreaker(
                nome, self.cfg.breaker_limite_falhas, self.cfg.breaker_cooldown_ms / 1000, ao_mudar=self._ao_mudar
            ),
            retry=self.retry,
            metricas=self.metricas,
            cache=self.cache if cache else None,
        )
        self.todos[nome] = conector
        return conector

    def registrar_webhook(self, destino: str, url: str, timeout_ms: int | None) -> ConectorHTTP:
        return self._criar(f"webhook:{destino}", url, timeout_ms, cache=False)

    def webhook(self, destino: str) -> ConectorHTTP:
        return self.todos[f"webhook:{destino}"]
