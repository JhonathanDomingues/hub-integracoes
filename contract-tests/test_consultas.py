"""Contrato de /empresas, /cep e /feriados."""

import pytest

from conftest import (
    CNPJ_ALFANUMERICO,
    CNPJ_CEP_DESCONHECIDO,
    CNPJ_COMPLETO,
    CNPJ_SEM_COORDENADAS,
    CNPJ_VALIDO_INEXISTENTE,
    SEM_CACHE,
)

CHAVES_EMPRESA = {"cnpj", "razao_social", "nome_fantasia", "situacao", "endereco", "clima", "fontes", "erros", "parcial"}
CHAVES_ENDERECO = {"cep", "logradouro", "numero", "complemento", "bairro", "municipio", "uf", "latitude", "longitude", "fonte"}


def test_empresa_completa(hub, mock):
    r = hub.get("/empresas/12.345.678000195", headers=SEM_CACHE)
    assert r.status_code == 200, r.text
    assert r.headers["content-type"].startswith("application/json")
    corpo = r.json()
    assert set(corpo) == CHAVES_EMPRESA
    assert set(corpo["endereco"]) == CHAVES_ENDERECO
    assert corpo["cnpj"] == CNPJ_COMPLETO
    assert corpo["razao_social"] == "ROBOTICA EXEMPLO LTDA"
    assert corpo["situacao"] == "ATIVA"
    assert corpo["endereco"]["cep"] == "01310100"
    assert corpo["endereco"]["numero"] == "1000"
    assert corpo["endereco"]["fonte"] in ("brasilapi:cep", "viacep")
    assert corpo["endereco"]["latitude"] == pytest.approx(-23.5613)
    assert corpo["clima"]["fonte"] == "open-meteo"
    assert set(corpo["clima"]) == {"temperatura_c", "vento_kmh", "codigo_tempo", "descricao", "horario", "fonte"}
    assert corpo["fontes"][0] == "brasilapi:cnpj"
    assert {"brasilapi:cep", "open-meteo"} <= set(corpo["fontes"])
    assert corpo["parcial"] is False and corpo["erros"] == []


def test_empresa_sem_coordenadas_nao_tem_clima_mas_nao_e_parcial(hub, mock):
    corpo = hub.get(f"/empresas/{CNPJ_SEM_COORDENADAS}", headers=SEM_CACHE).json()
    assert corpo["clima"] is None
    assert corpo["nome_fantasia"] is None
    assert corpo["parcial"] is False


def test_cep_desconhecido_usa_endereco_do_cnpj(hub, mock):
    corpo = hub.get(f"/empresas/{CNPJ_CEP_DESCONHECIDO}", headers=SEM_CACHE).json()
    assert corpo["situacao"] == "BAIXADA"
    assert corpo["endereco"]["fonte"] == "brasilapi:cnpj"
    assert corpo["endereco"]["logradouro"] == "RUA DAS FLORES"
    assert corpo["fontes"] == ["brasilapi:cnpj"]
    assert corpo["parcial"] is False


def test_cnpj_alfanumerico(hub, mock):
    r = hub.get("/empresas/12.abc.34501de-35", headers=SEM_CACHE)
    assert r.status_code == 200
    assert r.json()["cnpj"] == CNPJ_ALFANUMERICO


@pytest.mark.parametrize("cnpj", ["12345678000194", "00000000000000", "123", "12ABC34501DE36", "abcdefghijklmn"])
def test_cnpj_invalido(hub, mock, cnpj):
    antes = mock.contadores().get("brasilapi-cnpj", 0)
    r = hub.get(f"/empresas/{cnpj}")
    assert r.status_code == 400
    assert r.json()["erro"] == "cnpj_invalido"
    assert isinstance(r.json()["mensagem"], str)
    assert mock.contadores().get("brasilapi-cnpj", 0) == antes  # validou antes de chamar


def test_cnpj_nao_encontrado(hub, mock):
    r = hub.get(f"/empresas/{CNPJ_VALIDO_INEXISTENTE}")
    assert r.status_code == 404 and r.json()["erro"] == "cnpj_nao_encontrado"


def test_fallback_viacep_quando_brasilapi_cep_falha(hub, mock):
    mock.modo("brasilapi-cep", "500")
    corpo = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "viacep"
    assert corpo["endereco"]["latitude"] is None
    assert corpo["clima"] is None
    assert corpo["parcial"] is True
    assert corpo["erros"] == [{"fonte": "brasilapi:cep", "motivo": "http_500"}]
    assert "viacep" in corpo["fontes"]


def test_viacep_fora_nao_afeta(hub, mock):
    mock.modo("viacep", "503")
    corpo = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "brasilapi:cep"
    assert corpo["parcial"] is False


def test_primeiro_que_responde_vence(hub, mock):
    mock.modo("brasilapi-cep", "lento", atraso_ms=400)
    corpo = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "viacep"
    # a BrasilAPI chegou depois, mas trouxe as coordenadas do clima
    assert corpo["clima"] is not None
    assert corpo["fontes"] == ["brasilapi:cnpj", "viacep", "brasilapi:cep", "open-meteo"]
    assert corpo["parcial"] is False


def test_todas_as_fontes_de_cep_fora(hub, mock):
    mock.modo("brasilapi-cep", "500")
    mock.modo("viacep", "500")
    corpo = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "brasilapi:cnpj"
    assert corpo["endereco"]["logradouro"] == "AVENIDA PAULISTA"
    assert corpo["erros"] == [{"fonte": "brasilapi:cep", "motivo": "http_500"}, {"fonte": "viacep", "motivo": "http_500"}]
    assert corpo["parcial"] is True


def test_timeout_no_clima_degrada(hub, mock):
    mock.modo("open-meteo", "timeout")
    corpo = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE).json()
    assert corpo["clima"] is None
    assert corpo["erros"] == [{"fonte": "open-meteo", "motivo": "timeout"}]
    assert corpo["parcial"] is True


def test_retry_recupera_falha_transitoria(hub, mock):
    mock.modo("brasilapi-cnpj", "503", vezes=2)
    antes = mock.contadores().get("brasilapi-cnpj", 0)
    r = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE)
    assert r.status_code == 200
    assert mock.contadores()["brasilapi-cnpj"] - antes == 3


def test_erro_4xx_nao_tem_retry(hub, mock):
    mock.modo("brasilapi-cnpj", "400")
    antes = mock.contadores().get("brasilapi-cnpj", 0)
    r = hub.get(f"/empresas/{CNPJ_COMPLETO}", headers=SEM_CACHE)
    assert r.status_code == 503
    assert r.json()["motivo"] == "http_400"
    assert mock.contadores()["brasilapi-cnpj"] - antes == 1


def test_cache_de_leitura(hub, mock):
    hub.get("/cep/30130010")  # aquece (ou já estava em cache)
    antes = mock.contadores()
    r = hub.get("/cep/30130-010")
    assert r.status_code == 200 and r.json()["municipio"] == "Belo Horizonte"
    depois = mock.contadores()
    for servico in ("brasilapi-cep", "viacep"):
        assert depois.get(servico, 0) == antes.get(servico, 0)
    hub.get("/cep/30130010", headers=SEM_CACHE)
    depois_sem_cache = mock.contadores()
    assert sum(depois_sem_cache.get(s, 0) for s in ("brasilapi-cep", "viacep")) > sum(
        depois.get(s, 0) for s in ("brasilapi-cep", "viacep")
    )


def test_cep(hub, mock):
    corpo = hub.get("/cep/01001-000", headers=SEM_CACHE).json()
    assert set(corpo) == {"cep", "logradouro", "bairro", "municipio", "uf", "latitude", "longitude", "fonte"}
    assert corpo["cep"] == "01001000"
    assert corpo["uf"] == "SP"
    assert corpo["fonte"] in ("brasilapi:cep", "viacep")


def test_cep_fallback(hub, mock):
    mock.modo("brasilapi-cep", "503")
    corpo = hub.get("/cep/80010000", headers=SEM_CACHE).json()
    assert corpo["fonte"] == "viacep"
    assert corpo["municipio"] == "Curitiba"


def test_cep_erros(hub, mock):
    r = hub.get("/cep/123")
    assert r.status_code == 400 and r.json()["erro"] == "cep_invalido"
    r = hub.get("/cep/69999999", headers=SEM_CACHE)
    assert r.status_code == 404 and r.json()["erro"] == "cep_nao_encontrado"
    mock.modo("brasilapi-cep", "500")
    mock.modo("viacep", "500")
    r = hub.get("/cep/40020000", headers=SEM_CACHE)
    assert r.status_code == 503
    assert r.json()["erro"] == "fonte_indisponivel"


def test_feriados(hub, mock):
    corpo = hub.get("/feriados/2026").json()
    assert corpo["ano"] == 2026 and corpo["fonte"] == "brasilapi"
    assert {"data": "2026-12-25", "nome": "Natal", "tipo": "national"} in corpo["feriados"]
    for ano in ("1899", "2200", "20x6"):
        r = hub.get(f"/feriados/{ano}")
        assert r.status_code == 400 and r.json()["erro"] == "ano_invalido"
