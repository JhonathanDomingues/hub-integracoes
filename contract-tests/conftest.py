"""Suíte black-box do contrato. Roda contra qualquer implementação:

    HUB_URL=http://localhost:8001 pytest contract-tests   # Python
    HUB_URL=http://localhost:8002 pytest contract-tests   # Go

Requer o mock-server (MOCK_URL) e o hub configurado para usá-lo, com
PAINEL_WEBHOOK_SECRET igual a HUB_PAINEL_SECRET. Os testes mudam o modo do
mock e fecham os breakers do hub entre um teste e outro, então rode-os em série.
"""

from __future__ import annotations

import hashlib
import hmac
import json
import os
import time
import uuid

import httpx
import pytest

HUB_URL = os.getenv("HUB_URL", "http://localhost:8001").rstrip("/")
MOCK_URL = os.getenv("MOCK_URL", "http://localhost:9000").rstrip("/")
SEGREDO = os.getenv("HUB_PAINEL_SECRET", "segredo-de-teste")

# Dados fictícios conhecidos pelo mock-server
CNPJ_COMPLETO = "12345678000195"  # CEP 01310100, com coordenadas
CNPJ_SEM_COORDENADAS = "98765432000198"  # CEP 20040020, sem coordenadas
CNPJ_CEP_DESCONHECIDO = "45123098000102"  # CEP que nenhuma fonte conhece
CNPJ_ALFANUMERICO = "12ABC34501DE35"
CNPJ_VALIDO_INEXISTENTE = "11222333000181"

SEM_CACHE = {"Cache-Control": "no-cache"}


@pytest.fixture(scope="session")
def hub():
    with httpx.Client(base_url=HUB_URL, timeout=30) as cliente:
        prazo = time.monotonic() + 30
        while True:
            try:
                if cliente.get("/health").status_code == 200:
                    break
            except httpx.TransportError:
                pass
            if time.monotonic() > prazo:
                pytest.exit(f"hub não respondeu em {HUB_URL}/health", returncode=2)
            time.sleep(0.5)
        yield cliente


@pytest.fixture(scope="session")
def mock_cliente():
    with httpx.Client(base_url=MOCK_URL, timeout=10) as cliente:
        try:
            cliente.get("/health").raise_for_status()
        except httpx.HTTPError:
            pytest.exit(f"mock-server não respondeu em {MOCK_URL}", returncode=2)
        yield cliente


class Mock:
    def __init__(self, cliente: httpx.Client) -> None:
        self.cliente = cliente

    def modo(self, servico: str, modo: str, **extra) -> None:
        self.cliente.post("/__admin/modo", json={"servico": servico, "modo": modo, **extra}).raise_for_status()

    def reset(self) -> None:
        self.cliente.post("/__admin/reset").raise_for_status()

    def contadores(self) -> dict[str, int]:
        return self.cliente.get("/__admin/contadores").json()

    def webhooks(self, nome: str) -> list[dict]:
        return self.cliente.get(f"/__admin/webhooks/{nome}").json()["itens"]


def fechar_breakers(hub: httpx.Client) -> None:
    for conector in hub.get("/status/conectores").json()["conectores"]:
        if conector["estado"] != "closed":
            hub.post(f"/status/conectores/{conector['nome']}/reset").raise_for_status()


@pytest.fixture
def mock(mock_cliente, hub):
    m = Mock(mock_cliente)
    m.reset()
    fechar_breakers(hub)
    yield m
    m.reset()
    fechar_breakers(hub)


def assinar(corpo: bytes, segredo: str = SEGREDO) -> str:
    return hmac.new(segredo.encode(), corpo, hashlib.sha256).hexdigest()


def evento_run(robo: str | None = None, status: str = "success", itens: int = 42, erro: str | None = None) -> tuple[str, bytes]:
    """Evento no formato real do painel-robos (painel-robos/server/src/webhook.ts)."""
    robo = robo or f"Robô Teste {uuid.uuid4().hex[:8]}"
    corpo = {
        "event": "run.finished",
        "delivery_id": str(uuid.uuid4()),
        "sent_at": "2026-12-09T11:05:31.002Z",
        "run": {
            "id": f"run-{uuid.uuid4().hex[:12]}",
            "robot_id": "rb-teste",
            "robot_nome": robo,
            "status": status,
            "trigger": "manual",
            "params": {},
            "attempts": 1,
            "items_collected": itens,
            "error": erro,
            "created_at": "2026-12-09T10:59:59.000Z",
            "started_at": "2026-12-09T11:00:00.000Z",
            "finished_at": "2026-12-09T11:05:30.000Z",
            "duration_ms": 330000,
            "logs_tail": ["ok"],
        },
    }
    return robo, json.dumps(corpo, ensure_ascii=False).encode()


def enviar_evento(hub: httpx.Client, corpo: bytes, *, chave: str | None = None, assinatura: str | None = None):
    headers = {"Content-Type": "application/json", "X-Signature": assinatura if assinatura is not None else assinar(corpo)}
    if chave:
        headers["Idempotency-Key"] = chave
    return hub.post("/eventos/painel-robos", content=corpo, headers=headers)


def status_conectores(hub: httpx.Client) -> dict[str, dict]:
    return {c["nome"]: c for c in hub.get("/status/conectores").json()["conectores"]}
