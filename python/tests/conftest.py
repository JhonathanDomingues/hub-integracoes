"""Fixtures dos testes de API: hub real, com as APIs externas simuladas pelo respx."""

from __future__ import annotations

import hashlib
import hmac
import json
from pathlib import Path

import httpx
import pytest
import respx
from fastapi.testclient import TestClient

from hub.app import criar_app
from hub.config import Config

CONTRATO = Path(__file__).resolve().parents[2] / "contract"
SEGREDO = "segredo-de-teste"

BRASILAPI = "http://brasilapi.test/api"
VIACEP = "http://viacep.test/ws"
OPENMETEO = "http://openmeteo.test/v1"
CHAT = "http://hooks.test/chat"
AUDITORIA = "http://hooks.test/auditoria"

CNPJ = "12345678000195"
EMPRESA = {
    "cnpj": CNPJ,
    "razao_social": "ROBOTICA EXEMPLO LTDA",
    "nome_fantasia": "ROBOEX",
    "descricao_situacao_cadastral": "ATIVA",
    "descricao_tipo_de_logradouro": "AVENIDA",
    "logradouro": "PAULISTA",
    "numero": "1000",
    "complemento": "",
    "bairro": "BELA VISTA",
    "cep": "01310100",
    "municipio": "SAO PAULO",
    "uf": "SP",
}
CEP_BRASILAPI = {
    "cep": "01310100",
    "state": "SP",
    "city": "São Paulo",
    "neighborhood": "Bela Vista",
    "street": "Avenida Paulista",
    "location": {"type": "Point", "coordinates": {"longitude": "-46.6565", "latitude": "-23.5613"}},
}
CEP_VIACEP = {"cep": "01310-100", "logradouro": "Avenida Paulista", "bairro": "Bela Vista", "localidade": "São Paulo", "uf": "SP"}
CLIMA = {"current": {"time": "2026-12-09T15:00", "temperature_2m": 27.5, "wind_speed_10m": 11.0, "weather_code": 3}}


@pytest.fixture
def cfg() -> Config:
    return Config(
        brasilapi_url=BRASILAPI,
        viacep_url=VIACEP,
        openmeteo_url=OPENMETEO,
        timeout_ms=500,
        retry_tentativas=3,
        retry_base_ms=1,
        retry_max_ms=5,
        breaker_limite_falhas=5,
        breaker_cooldown_ms=60_000,
        contract_dir=CONTRATO,
    )


@pytest.fixture
def externos():
    """Rotas padrão (tudo saudável). Cada teste sobrescreve o que precisar."""
    with respx.mock(assert_all_called=False) as mock:
        mock.get(f"{BRASILAPI}/cnpj/v1/{CNPJ}", name="cnpj").respond(json=EMPRESA)
        mock.get(f"{BRASILAPI}/cep/v2/01310100", name="cep_brasilapi").respond(json=CEP_BRASILAPI)
        mock.get(f"{VIACEP}/01310100/json/", name="viacep").respond(json=CEP_VIACEP)
        mock.get(f"{OPENMETEO}/forecast", name="clima").respond(json=CLIMA)
        mock.post(CHAT, name="chat").respond(json={"ok": True})
        mock.post(AUDITORIA, name="auditoria").respond(json={"ok": True})
        yield mock


@pytest.fixture
def cliente(cfg, externos, monkeypatch):
    monkeypatch.setenv("PAINEL_WEBHOOK_SECRET", SEGREDO)
    monkeypatch.setenv("NOTIFY_WEBHOOK_URL", CHAT)
    monkeypatch.setenv("AUDITORIA_WEBHOOK_URL", AUDITORIA)
    with TestClient(criar_app(cfg)) as c:
        yield c


def assinar(corpo: bytes, segredo: str = SEGREDO) -> str:
    return hmac.new(segredo.encode(), corpo, hashlib.sha256).hexdigest()


def evento_run(robo: str = "Coletor Diário", status: str = "success", itens: int = 42, entrega: str = "entrega-1") -> bytes:
    """Evento no formato real do painel-robos (painel-robos/server/src/webhook.ts)."""
    return json.dumps(
        {
            "event": "run.finished",
            "delivery_id": entrega,
            "sent_at": "2026-12-09T11:05:31.002Z",
            "run": {
                "id": "run-1",
                "robot_id": "rb-coletor",
                "robot_nome": robo,
                "status": status,
                "trigger": "schedule",
                "params": {},
                "attempts": 1,
                "items_collected": itens,
                "error": None if status != "failed" else "captcha",
                "created_at": "2026-12-09T10:59:59.000Z",
                "started_at": "2026-12-09T11:00:00.000Z",
                "finished_at": "2026-12-09T11:05:30.000Z",
                "duration_ms": 330000,
                "logs_tail": ["coleta concluída"],
            },
        },
        ensure_ascii=False,
    ).encode()


def corpo_enviado(rota: respx.Route, indice: int = -1) -> dict:
    return json.loads(rota.calls[indice].request.content)


__all__ = ["httpx"]
