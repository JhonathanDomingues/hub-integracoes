import asyncio

import httpx

from conftest import BRASILAPI, CNPJ, CEP_BRASILAPI, EMPRESA, VIACEP

SEM_CACHE = {"Cache-Control": "no-cache"}


def test_empresa_agrega_as_tres_fontes(cliente, externos):
    r = cliente.get("/empresas/12.345.678-0001-95".replace("-0001", "0001"))
    assert r.status_code == 200, r.text
    corpo = r.json()
    assert corpo["cnpj"] == CNPJ
    assert corpo["razao_social"] == "ROBOTICA EXEMPLO LTDA"
    assert corpo["situacao"] == "ATIVA"
    assert corpo["endereco"]["numero"] == "1000"
    assert corpo["endereco"]["complemento"] is None
    assert corpo["endereco"]["latitude"] == -23.5613
    assert corpo["clima"]["descricao"] == "nublado"
    assert corpo["parcial"] is False and corpo["erros"] == []
    assert corpo["fontes"][0] == "brasilapi:cnpj" and "open-meteo" in corpo["fontes"]
    # coordenadas repassadas à Open-Meteo
    params = externos["clima"].calls.last.request.url.params
    assert (params["latitude"], params["longitude"]) == ("-23.5613", "-46.6565")


def test_cnpj_invalido_nao_chama_ninguem(cliente, externos):
    for valor in ("12345678000194", "00000000000000", "123", "abcdefghijklmn"):
        r = cliente.get(f"/empresas/{valor}")
        assert r.status_code == 400 and r.json()["erro"] == "cnpj_invalido"
    assert externos["cnpj"].call_count == 0


def test_cnpj_nao_encontrado(cliente, externos):
    externos.get(f"{BRASILAPI}/cnpj/v1/11222333000181").respond(404, json={"message": "não encontrado"})
    r = cliente.get("/empresas/11222333000181")
    assert r.status_code == 404 and r.json()["erro"] == "cnpj_nao_encontrado"


def test_fallback_para_viacep_quando_brasilapi_cep_falha(cliente, externos):
    externos["cep_brasilapi"].respond(500)
    r = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE)
    corpo = r.json()
    assert r.status_code == 200
    assert corpo["endereco"]["fonte"] == "viacep"
    assert corpo["clima"] is None  # sem coordenadas, sem clima
    assert corpo["parcial"] is True
    assert corpo["erros"] == [{"fonte": "brasilapi:cep", "motivo": "http_500"}]
    assert externos["cep_brasilapi"].call_count == 3  # retry em erro transitório


def test_viacep_falhando_nao_afeta_quando_brasilapi_responde(cliente, externos):
    externos["viacep"].respond(503)
    corpo = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "brasilapi:cep"
    assert corpo["parcial"] is False


def test_primeiro_que_responde_vence(cliente, externos):
    async def lenta(request):
        await asyncio.sleep(0.2)
        return httpx.Response(200, json=CEP_BRASILAPI)

    externos["cep_brasilapi"].side_effect = lenta
    corpo = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "viacep"
    # a BrasilAPI chegou depois, mas suas coordenadas ainda alimentam o clima
    assert corpo["endereco"]["latitude"] == -23.5613
    assert corpo["clima"] is not None
    assert corpo["fontes"] == ["brasilapi:cnpj", "viacep", "brasilapi:cep", "open-meteo"]


def test_ambas_fontes_de_cep_falham_usa_endereco_do_cnpj(cliente, externos):
    externos["cep_brasilapi"].respond(500)
    externos["viacep"].mock(side_effect=httpx.ConnectError("recusada"))
    corpo = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE).json()
    assert corpo["endereco"]["fonte"] == "brasilapi:cnpj"
    assert corpo["endereco"]["logradouro"] == "AVENIDA PAULISTA"
    assert corpo["erros"] == [
        {"fonte": "brasilapi:cep", "motivo": "http_500"},
        {"fonte": "viacep", "motivo": "conexao"},
    ]


def test_timeout_no_clima_degrada(cliente, externos):
    externos["clima"].mock(side_effect=httpx.ReadTimeout("lento"))
    corpo = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE).json()
    assert corpo["clima"] is None
    assert corpo["erros"] == [{"fonte": "open-meteo", "motivo": "timeout"}]
    assert corpo["parcial"] is True


def test_cnpj_indisponivel_e_breaker_abre(cliente, externos):
    externos["cnpj"].respond(502)
    r = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE)
    assert r.status_code == 503
    assert r.json() == {
        "erro": "fonte_indisponivel",
        "mensagem": "A fonte brasilapi:cnpj está indisponível (http_502).",
        "fonte": "brasilapi:cnpj",
        "motivo": "http_502",
    }
    cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE)  # 6 falhas >= limite 5
    status = {c["nome"]: c for c in cliente.get("/status/conectores").json()["conectores"]}
    assert status["brasilapi"]["estado"] == "open"

    chamadas = externos["cnpj"].call_count
    r = cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE)
    assert r.json()["motivo"] == "circuito_aberto"
    assert int(r.headers["Retry-After"]) >= 1
    assert externos["cnpj"].call_count == chamadas  # falha rápida, sem chamada

    assert cliente.post("/status/conectores/brasilapi/reset").json()["estado"] == "closed"
    externos["cnpj"].respond(json=EMPRESA)
    assert cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE).status_code == 200
    assert cliente.post("/status/conectores/nao-existe/reset").status_code == 404


def test_cache_evita_nova_chamada(cliente, externos):
    cliente.get(f"/empresas/{CNPJ}")
    antes = {n: externos[n].call_count for n in ("cnpj", "cep_brasilapi", "viacep", "clima")}
    assert cliente.get(f"/empresas/{CNPJ}").status_code == 200
    depois = {n: externos[n].call_count for n in antes}
    assert antes == depois
    cliente.get(f"/empresas/{CNPJ}", headers=SEM_CACHE)
    assert externos["cnpj"].call_count == antes["cnpj"] + 1


def test_cep_com_fallback_e_validacao(cliente, externos):
    assert cliente.get("/cep/01310-100").json()["fonte"] in ("brasilapi:cep", "viacep")
    assert cliente.get("/cep/123").json()["erro"] == "cep_invalido"

    externos.get(f"{BRASILAPI}/cep/v2/99999999").respond(404, json={})
    externos.get(f"{VIACEP}/99999999/json/").respond(json={"erro": "true"})
    r = cliente.get("/cep/99999999")
    assert r.status_code == 404 and r.json()["erro"] == "cep_nao_encontrado"

    externos.get(f"{BRASILAPI}/cep/v2/80010000").respond(500)
    externos.get(f"{VIACEP}/80010000/json/").respond(503)
    r = cliente.get("/cep/80010000")
    assert r.status_code == 503
    assert r.json()["fonte"] == "brasilapi:cep" and r.json()["motivo"] == "http_500"


def test_feriados(cliente, externos):
    externos.get(f"{BRASILAPI}/feriados/v1/2026").respond(
        json=[{"date": "2026-12-25", "name": "Natal", "type": "national"}]
    )
    assert cliente.get("/feriados/2026").json() == {
        "ano": 2026,
        "feriados": [{"data": "2026-12-25", "nome": "Natal", "tipo": "national"}],
        "fonte": "brasilapi",
    }
    assert cliente.get("/feriados/1800").status_code == 400
    assert cliente.get("/feriados/abcd").json()["erro"] == "ano_invalido"


def test_observabilidade(cliente):
    r = cliente.get("/health", headers={"X-Request-ID": "abc-123"})
    assert r.json() == {"status": "ok", "implementacao": "python", "store": "memory"}
    assert r.headers["X-Request-ID"] == "abc-123"
    assert len(cliente.get("/health", headers={"X-Request-ID": "invalido com espaco"}).headers["X-Request-ID"]) == 32

    cliente.get(f"/empresas/{CNPJ}")
    texto = cliente.get("/metrics").text
    assert 'hub_http_requests_total{metodo="GET",rota="/empresas/{cnpj}",status="200"} 1' in texto
    assert 'hub_conector_duracao_segundos_bucket{conector="brasilapi",le="+Inf"}' in texto
    assert 'hub_circuit_breaker_estado{conector="brasilapi"} 0' in texto
    assert "# TYPE hub_conector_duracao_segundos histogram" in texto


def test_rota_inexistente_tem_erro_padronizado(cliente):
    r = cliente.get("/nao-existe")
    assert r.status_code == 404 and r.json()["erro"] == "nao_encontrado"
    r = cliente.delete("/health")
    assert r.status_code == 405 and r.json()["erro"] == "metodo_nao_permitido"


def test_swagger_usa_o_contrato(cliente):
    assert cliente.get("/openapi.json").json()["info"]["title"] == "Hub de Integrações"
    assert cliente.get("/openapi.yaml").text.startswith("openapi: 3.1.0")
