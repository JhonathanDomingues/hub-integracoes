import hashlib
import hmac
from pathlib import Path

import pytest

from hub.rotas import (
    ConfigRotas,
    ErroConfiguracao,
    ErroMapeamento,
    RegraMapeamento,
    assinatura_valida,
    carregar_rotas,
    como_texto,
    expandir_ambiente,
    formatar_data,
    mapear,
)

CONTRATO = Path(__file__).resolve().parents[2] / "contract"

EVENTO = {
    "event": "run.finished",
    "run": {
        "id": "run-1",
        "robot_nome": "Coletor Diário",
        "status": "SUCCESS",
        "items_collected": 42,
        "started_at": "2026-12-09T08:00:00-03:00",
        "finished_at": "2026-12-09T08:05:30.123Z",
        "error": None,
    },
}


def regras(*itens):
    return [RegraMapeamento.model_validate(i) for i in itens]


def test_template_do_painel_de_robos():
    saida = mapear(EVENTO, regras({"para": "text", "template": "Robô {run.robot_nome} terminou com status {run.status} ({run.items_collected} itens)"}))
    assert saida == {"text": "Robô Coletor Diário terminou com status SUCCESS (42 itens)"}


def test_dot_path_aninhado_transformacoes_e_padrao():
    saida = mapear(
        EVENTO,
        regras(
            {"para": "tipo", "valor": "execucao_robo"},
            {"de": "run.robot_nome", "para": "execucao.robo", "transformar": "upper"},
            {"de": "run.status", "para": "execucao.status", "transformar": "lower"},
            {"de": "run.finished_at", "para": "execucao.fim", "transformar": "data", "formato": "%d/%m/%Y %H:%M:%S"},
            {"de": "run.error", "para": "execucao.erro", "padrao": "sem erro"},
            {"de": "run.inexistente", "para": "execucao.x"},
        ),
    )
    assert saida == {
        "tipo": "execucao_robo",
        "execucao": {
            "robo": "COLETOR DIÁRIO",
            "status": "success",
            "fim": "09/12/2026 08:05:30",
            "erro": "sem erro",
            "x": None,
        },
    }


def test_template_com_campo_ausente_vira_texto_vazio():
    assert mapear({"a": 1}, regras({"para": "t", "template": "[{b.c}]"})) == {"t": "[]"}


def test_lista_por_indice():
    assert mapear({"itens": [{"id": 7}]}, regras({"de": "itens.0.id", "para": "primeiro"})) == {"primeiro": 7}


@pytest.mark.parametrize(
    "valor, texto",
    [(None, ""), (True, "true"), (False, "false"), (42, "42"), (42.0, "42"), (1.5, "1.5"), ("x", "x"), ({"b": 1, "a": [1, "é"]}, '{"a":[1,"é"],"b":1}')],
)
def test_conversao_para_texto(valor, texto):
    assert como_texto(valor) == texto


@pytest.mark.parametrize(
    "entrada, formato, saida",
    [
        ("2026-12-09", "%d/%m/%Y", "09/12/2026"),
        ("2026-12-09T08:05:30-03:00", "%H:%M", "08:05"),  # mantém o fuso original
        ("2026-12-09T23:59:59.999999999Z", "%Y%m%d %H%M%S %%", "20261209 235959 %"),
    ],
)
def test_formatar_data(entrada, formato, saida):
    assert formatar_data(entrada, formato) == saida


@pytest.mark.parametrize("entrada", ["09/12/2026", "2026-02-30", "2026-12-09T25:00:00Z", "2026-12-09 08:00:00", 20261209, "2026-12-09T08:00:00+99:00"])
def test_data_invalida(entrada):
    with pytest.raises(ErroMapeamento):
        formatar_data(entrada, "%Y")


def test_regra_invalida():
    with pytest.raises(ValueError):
        RegraMapeamento.model_validate({"para": "x"})
    with pytest.raises(ValueError):
        RegraMapeamento.model_validate({"para": "x", "de": "a", "valor": 1})
    with pytest.raises(ValueError):
        RegraMapeamento.model_validate({"para": "x", "de": "a", "transformar": "data", "formato": "%Q"})


def test_conflito_de_caminho():
    with pytest.raises(ErroMapeamento):
        mapear({"a": 1}, regras({"para": "x", "valor": 1}, {"para": "x.y", "valor": 2}))


def test_expandir_ambiente(monkeypatch):
    monkeypatch.setenv("HUB_X", "http://x")
    monkeypatch.delenv("HUB_Y", raising=False)
    assert expandir_ambiente("${HUB_X}/a ${HUB_Y:-padrao} [${HUB_Y}]") == "http://x/a padrao []"


def test_carrega_o_routes_yaml_do_contrato(monkeypatch):
    monkeypatch.setenv("NOTIFY_WEBHOOK_URL", "http://chat.test/hook")
    config = carregar_rotas(CONTRATO / "routes.yaml")
    assert config.destinos["chat-notificacoes"].url == "http://chat.test/hook"
    nomes = [r.nome for r in config.rotas_para("painel-robos", "run.finished", EVENTO)]
    assert nomes == ["robos-fim-execucao-chat", "robos-fim-execucao-auditoria"]
    falha = {**EVENTO, "run": {**EVENTO["run"], "status": "failed"}}
    assert "robos-falha-alerta" in [r.nome for r in config.rotas_para("painel-robos", "run.finished", falha)]
    assert config.rotas_para("painel-robos", "run.started", EVENTO) == []


def test_referencia_quebrada_no_yaml(tmp_path):
    arquivo = tmp_path / "routes.yaml"
    arquivo.write_text(
        "versao: 1\norigens: {a: {}}\ndestinos: {}\n"
        "rotas: [{nome: r, origem: a, evento: e, destinos: [nao-existe], mapeamento: [{para: x, valor: 1}]}]\n"
    )
    with pytest.raises(ErroConfiguracao, match="destino desconhecido"):
        carregar_rotas(arquivo)
    assert ConfigRotas  # import usado


def test_assinatura_hmac():
    corpo = b'{"event":"run.finished"}'
    assinatura = hmac.new(b"segredo", corpo, hashlib.sha256).hexdigest()
    assert assinatura_valida(corpo, "segredo", assinatura)
    assert assinatura_valida(corpo, "segredo", "sha256=" + assinatura.upper())
    assert not assinatura_valida(corpo, "outro", assinatura)
    assert not assinatura_valida(corpo + b" ", "segredo", assinatura)
    assert not assinatura_valida(corpo, "segredo", "")
