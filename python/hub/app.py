"""Aplicação FastAPI: rotas HTTP, middleware de request_id/métricas e tratamento de erros."""

from __future__ import annotations

import logging
import re
import time
import uuid
from contextlib import asynccontextmanager
from typing import Any

import httpx
import yaml
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, PlainTextResponse, Response
from starlette.exceptions import HTTPException as StarletteHTTPException
from starlette.routing import Match
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from .config import Config
from .conectores import Conectores
from .consultas import Consultas, ErroHTTP
from .eventos import Eventos, RespostaPronta
from .logs import configurar, log, request_id_var
from .metricas import GaugeCallback, Metricas
from .rotas import carregar_rotas
from .store import criar_store

_REQUEST_ID_VALIDO = re.compile(r"[A-Za-z0-9._\-]{1,64}")


def _ao_mudar_breaker(nome: str, anterior: str, novo: str, falhas: int) -> None:
    mensagens = {
        "open": (logging.WARNING, "circuit breaker aberto"),
        "half-open": (logging.INFO, "circuit breaker meio-aberto"),
        "closed": (logging.INFO, "circuit breaker fechado"),
    }
    nivel, msg = mensagens[novo]
    log(nivel, msg, conector=nome, de=anterior, para=novo, falhas_consecutivas=falhas)


class MiddlewareObservabilidade:
    """ASGI puro (mais barato que BaseHTTPMiddleware): request_id, access log e métricas."""

    def __init__(self, app: ASGIApp, metricas: Metricas, rotas_app) -> None:
        self.app = app
        self.metricas = metricas
        self.rotas_app = rotas_app

    def _rota(self, scope: Scope) -> str:
        for rota in self.rotas_app():
            if rota.matches(scope)[0] == Match.FULL:
                return rota.path
        return "desconhecida"

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return
        recebido = dict(scope["headers"]).get(b"x-request-id", b"").decode("latin-1")
        request_id = recebido if _REQUEST_ID_VALIDO.fullmatch(recebido) else uuid.uuid4().hex
        token = request_id_var.set(request_id)
        inicio = time.perf_counter()
        status = 500

        async def enviar(mensagem: Message) -> None:
            nonlocal status
            if mensagem["type"] == "http.response.start":
                status = mensagem["status"]
                mensagem.setdefault("headers", [])
                mensagem["headers"] = [*mensagem["headers"], (b"x-request-id", request_id.encode())]
            await send(mensagem)

        try:
            await self.app(scope, receive, enviar)
        finally:
            duracao = time.perf_counter() - inicio
            rota = self._rota(scope)
            self.metricas.requisicoes.inc(metodo=scope["method"], rota=rota, status=str(status))
            self.metricas.duracao_http.observar(duracao, rota=rota)
            if rota not in ("/metrics", "/health"):
                log(
                    logging.INFO,
                    "requisicao",
                    metodo=scope["method"],
                    rota=rota,
                    caminho=scope["path"],
                    status=status,
                    duracao_ms=round(duracao * 1000, 2),
                )
            request_id_var.reset(token)


def _resposta(pronta: RespostaPronta) -> Response:
    return Response(pronta.corpo, status_code=pronta.status, media_type="application/json", headers=pronta.headers)


def _ler_cache(request: Request) -> bool:
    return "no-cache" not in request.headers.get("cache-control", "").lower()


def criar_app(cfg: Config | None = None, *, transporte: httpx.AsyncBaseTransport | None = None) -> FastAPI:
    """Fábrica da aplicação. ``transporte`` permite injetar um mock (respx) nos testes."""
    cfg = cfg or Config.from_env()
    metricas = Metricas()
    rotas_cfg = carregar_rotas(cfg.routes_file)
    contrato = yaml.safe_load(cfg.openapi_file.read_text(encoding="utf-8")) if cfg.openapi_file.is_file() else None

    estado: dict[str, Any] = {}

    @asynccontextmanager
    async def ciclo_de_vida(app: FastAPI):
        cliente = httpx.AsyncClient(
            transport=transporte,
            limits=httpx.Limits(max_connections=512, max_keepalive_connections=128),
            follow_redirects=False,
        )
        conectores = Conectores(cfg, cliente, metricas, _ao_mudar_breaker)
        store = criar_store(cfg.store, cfg.database_url, cfg.schema_file)
        await store.iniciar()
        estado.update(
            conectores=conectores,
            consultas=Consultas(conectores),
            eventos=Eventos(rotas_cfg, conectores, store, metricas, cfg.idempotencia_ttl_horas * 3600),
            store=store,
        )
        metricas.registrar_gauge(
            GaugeCallback(
                "hub_circuit_breaker_estado",
                "Estado do circuit breaker por conector (0=closed, 1=half-open, 2=open).",
                lambda: {(("conector", n),): c.breaker.valor_metrica() for n, c in conectores.todos.items()},
            )
        )
        log(logging.INFO, "hub iniciado", implementacao="python", porta=cfg.port, store=store.nome,
            rotas=len(rotas_cfg.rotas))
        try:
            yield
        finally:
            await cliente.aclose()
            await store.fechar()
            log(logging.INFO, "hub encerrado")

    app = FastAPI(
        title="Hub de Integrações (Python)",
        version="1.0.0",
        lifespan=ciclo_de_vida,
        docs_url="/docs",
        redoc_url=None,
    )
    if contrato is not None:
        app.openapi = lambda: contrato  # type: ignore[method-assign]  # o contrato é a fonte da verdade
    app.add_middleware(MiddlewareObservabilidade, metricas=metricas, rotas_app=lambda: app.router.routes)

    # ------------------------------------------------------------------ erros

    @app.exception_handler(ErroHTTP)
    async def _erro_http(_: Request, exc: ErroHTTP) -> JSONResponse:
        return JSONResponse(exc.corpo(), status_code=exc.status, headers=exc.headers)

    @app.exception_handler(StarletteHTTPException)
    async def _erro_starlette(_: Request, exc: StarletteHTTPException) -> JSONResponse:
        codigos = {404: ("nao_encontrado", "Rota não encontrada."), 405: ("metodo_nao_permitido", "Método não permitido.")}
        erro, mensagem = codigos.get(exc.status_code, ("erro_http", str(exc.detail)))
        return JSONResponse({"erro": erro, "mensagem": mensagem}, status_code=exc.status_code)

    @app.exception_handler(Exception)
    async def _erro_interno(_: Request, exc: Exception) -> JSONResponse:
        logging.getLogger("hub").exception("erro não tratado", extra={"campos": {"tipo": type(exc).__name__}})
        return JSONResponse({"erro": "erro_interno", "mensagem": "Erro interno."}, status_code=500)

    # ------------------------------------------------------------------ consultas

    @app.get("/empresas/{cnpj}")
    async def empresa(cnpj: str, request: Request):
        return await estado["consultas"].empresa(cnpj, _ler_cache(request))

    @app.get("/cep/{cep}")
    async def cep(cep: str, request: Request):
        return await estado["consultas"].cep(cep, _ler_cache(request))

    @app.get("/feriados/{ano}")
    async def feriados(ano: str, request: Request):
        return await estado["consultas"].feriados(ano, _ler_cache(request))

    # ------------------------------------------------------------------ eventos e DLQ

    @app.post("/eventos/{origem}")
    async def receber_evento(origem: str, request: Request):
        corpo = await request.body()
        headers = {k.lower(): v for k, v in request.headers.items()}
        return _resposta(await estado["eventos"].receber(origem, corpo, headers))

    @app.get("/dlq")
    async def listar_dlq(status: str | None = None):
        return {"itens": await estado["eventos"].listar_dlq(status)}

    @app.post("/dlq/{item_id}/retry")
    async def reprocessar_dlq(item_id: str):
        return await estado["eventos"].reprocessar(item_id)

    # ------------------------------------------------------------------ operação

    @app.get("/status/conectores")
    async def status_conectores():
        conectores = estado["conectores"].todos
        return {"conectores": [conectores[n].breaker.snapshot() for n in sorted(conectores)]}

    @app.post("/status/conectores/{nome}/reset")
    async def reset_conector(nome: str):
        conector = estado["conectores"].todos.get(nome)
        if conector is None:
            raise ErroHTTP(404, "conector_desconhecido", f"Conector '{nome}' não existe.")
        conector.breaker.reset()
        log(logging.INFO, "circuit breaker fechado manualmente", conector=nome)
        return conector.breaker.snapshot()

    @app.get("/health")
    async def health():
        store = estado["store"]
        ok = await store.saudavel()
        return JSONResponse(
            {"status": "ok" if ok else "degradado", "implementacao": "python", "store": store.nome},
            status_code=200 if ok else 503,
        )

    @app.get("/metrics")
    async def metrics():
        return PlainTextResponse(metricas.expor(), media_type="text/plain; version=0.0.4; charset=utf-8")

    @app.get("/openapi.yaml", include_in_schema=False)
    async def openapi_yaml():
        if contrato is None:
            raise ErroHTTP(404, "nao_encontrado", "Contrato não encontrado.")
        return Response(cfg.openapi_file.read_bytes(), media_type="application/yaml")

    return app


def main() -> None:
    import uvicorn

    cfg = Config.from_env()
    configurar(cfg.log_level)
    uvicorn.run(
        criar_app(cfg),
        host=cfg.host,
        port=cfg.port,
        log_config=None,
        access_log=False,
        timeout_graceful_shutdown=10,
    )
