"""Contrato do circuit breaker (closed -> open -> half-open -> closed)."""

import time

import pytest

from conftest import CNPJ_COMPLETO, SEM_CACHE, status_conectores


def test_status_lista_todos_os_conectores(hub, mock):
    conectores = status_conectores(hub)
    assert {"brasilapi", "viacep", "open-meteo", "webhook:chat-notificacoes", "webhook:auditoria"} <= set(conectores)
    assert list(conectores) == sorted(conectores)
    for c in conectores.values():
        assert set(c) == {"nome", "estado", "falhas_consecutivas", "limite_falhas", "cooldown_ms", "aberto_ate"}
        assert c["estado"] == "closed" and c["aberto_ate"] is None


def test_breaker_abre_falha_rapido_e_se_recupera(hub, mock):
    mock.modo("brasilapi-cnpj", "500")
    limite = status_conectores(hub)["brasilapi"]["limite_falhas"]

    for _ in range(limite):  # cada requisição faz até N tentativas
        r = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE)
        assert r.status_code == 503
        if status_conectores(hub)["brasilapi"]["estado"] == "open":
            break
    estado = status_conectores(hub)["brasilapi"]
    assert estado["estado"] == "open"
    assert estado["aberto_ate"] is not None

    # aberto: falha rápida, sem chamar a API
    antes = mock.contadores()["brasilapi-cnpj"]
    r = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE)
    assert r.status_code == 503
    assert r.json() | {"mensagem": ""} == {
        "erro": "fonte_indisponivel",
        "mensagem": "",
        "fonte": "brasilapi:cnpj",
        "motivo": "circuito_aberto",
    }
    assert int(r.headers["retry-after"]) >= 1
    assert mock.contadores()["brasilapi-cnpj"] == antes

    # a métrica reflete o estado aberto
    assert 'hub_circuit_breaker_estado{conector="brasilapi"} 2' in hub.get("/metrics").text

    # half-open depois do cooldown: a sonda bem-sucedida fecha o circuito
    cooldown_s = estado["cooldown_ms"] / 1000
    if cooldown_s > 10:
        pytest.skip(f"cooldown de {cooldown_s}s longo demais para esperar (use BREAKER_COOLDOWN_MS menor)")
    mock.reset()
    time.sleep(cooldown_s + 0.2)
    assert status_conectores(hub)["brasilapi"]["estado"] == "half-open"
    assert hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE).status_code == 200
    assert status_conectores(hub)["brasilapi"]["estado"] == "closed"


def test_reset_manual(hub, mock):
    r = hub.post("/status/conectores/viacep/reset")
    assert r.status_code == 200 and r.json()["estado"] == "closed"
    r = hub.post("/status/conectores/nao-existe/reset")
    assert r.status_code == 404 and r.json()["erro"] == "conector_desconhecido"
