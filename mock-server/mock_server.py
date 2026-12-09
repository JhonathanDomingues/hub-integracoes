"""Servidor fake das APIs externas usadas pelo hub.

Imita o formato de resposta da BrasilAPI (CNPJ, CEP v2, feriados), da ViaCEP e da
Open-Meteo, e recebe webhooks. Todos os dados são FICTÍCIOS.

Modos de falha (por serviço), em ordem de precedência:

1. query  ``?mock_mode=500``           (só aquela requisição)
2. header ``X-Mock-Mode: timeout``     (só aquela requisição)
3. modo fixo via ``POST /__admin/modo`` ``{"servico": "viacep", "modo": "500", "vezes": 2}``

Modos: ``normal``, ``lento`` (atraso de ``MOCK_LENTO_MS``, padrão 300 ms, e depois
responde normal), ``timeout`` (segura a conexão por 30 s) ou um código HTTP
(``500``, ``503``, ``429``, ``400``...). ``vezes`` limita quantas requisições o modo
fixo afeta; depois o serviço volta ao normal.

Serviços: brasilapi-cnpj, brasilapi-cep, brasilapi-feriados, viacep, open-meteo, webhook.

O estado (modos, contadores, webhooks recebidos) é por processo. Com
``--workers`` > 1 (usado no benchmark) os endpoints /__admin deixam de ser confiáveis.
"""

from __future__ import annotations

import asyncio
import os
import re
from collections import Counter, defaultdict, deque
from datetime import datetime, timezone
from typing import Any

from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse

SERVICOS = {"brasilapi-cnpj", "brasilapi-cep", "brasilapi-feriados", "viacep", "open-meteo", "webhook"}

LATENCIA_BASE_MS = int(os.getenv("MOCK_LATENCIA_MS", "0"))
LENTO_MS = int(os.getenv("MOCK_LENTO_MS", "300"))
TIMEOUT_S = 30

# --------------------------------------------------------------------------- dados

EMPRESAS: dict[str, dict[str, Any]] = {
    "12345678000195": {
        "razao_social": "ROBOTICA EXEMPLO LTDA",
        "nome_fantasia": "ROBOEX",
        "descricao_situacao_cadastral": "ATIVA",
        "descricao_tipo_de_logradouro": "AVENIDA",
        "logradouro": "PAULISTA",
        "numero": "1000",
        "complemento": "ANDAR 10",
        "bairro": "BELA VISTA",
        "cep": "01310100",
        "municipio": "SAO PAULO",
        "uf": "SP",
    },
    "98765432000198": {
        "razao_social": "DADOS ABERTOS TECNOLOGIA S.A.",
        "nome_fantasia": "",
        "descricao_situacao_cadastral": "ATIVA",
        "descricao_tipo_de_logradouro": "AVENIDA",
        "logradouro": "RIO BRANCO",
        "numero": "1",
        "complemento": "",
        "bairro": "CENTRO",
        "cep": "20040020",
        "municipio": "RIO DE JANEIRO",
        "uf": "RJ",
    },
    "45123098000102": {
        "razao_social": "COLETORA DE TESTE ME",
        "nome_fantasia": "COLETORA",
        "descricao_situacao_cadastral": "BAIXADA",
        "descricao_tipo_de_logradouro": "RUA",
        "logradouro": "DAS FLORES",
        "numero": "42",
        "complemento": "",
        "bairro": "JARDIM FICTICIO",
        "cep": "69999999",  # CEP que nenhuma das fontes conhece
        "municipio": "MANAUS",
        "uf": "AM",
    },
    "12ABC34501DE35": {  # CNPJ alfanumérico (IN RFB 2.229/2024)
        "razao_social": "EMPRESA ALFANUMERICA EXEMPLO LTDA",
        "nome_fantasia": "ALFA",
        "descricao_situacao_cadastral": "ATIVA",
        "descricao_tipo_de_logradouro": "PRACA",
        "logradouro": "DA SE",
        "numero": "S/N",
        "complemento": "",
        "bairro": "SE",
        "cep": "01001000",
        "municipio": "SAO PAULO",
        "uf": "SP",
    },
}

# cep -> (logradouro, bairro, cidade, uf, latitude, longitude)
CEPS: dict[str, tuple[str, str, str, str, str | None, str | None]] = {
    "01310100": ("Avenida Paulista", "Bela Vista", "São Paulo", "SP", "-23.5613", "-46.6565"),
    "01001000": ("Praça da Sé", "Sé", "São Paulo", "SP", "-23.5503", "-46.634"),
    "20040020": ("Avenida Rio Branco", "Centro", "Rio de Janeiro", "RJ", None, None),
    "30130010": ("Praça Sete de Setembro", "Centro", "Belo Horizonte", "MG", "-19.9191", "-43.9386"),
    "80010000": ("Praça Tiradentes", "Centro", "Curitiba", "PR", "-25.4284", "-49.2733"),
    "40020000": ("Avenida Sete de Setembro", "Centro", "Salvador", "BA", "-12.9777", "-38.5016"),
}

FERIADOS_FIXOS = [
    ("01-01", "Confraternização mundial"),
    ("04-21", "Tiradentes"),
    ("05-01", "Dia do trabalho"),
    ("09-07", "Independência do Brasil"),
    ("10-12", "Nossa Senhora Aparecida"),
    ("11-02", "Finados"),
    ("11-15", "Proclamação da República"),
    ("11-20", "Dia da consciência negra"),
    ("12-25", "Natal"),
]

# --------------------------------------------------------------------------- estado


class Estado:
    def __init__(self) -> None:
        self.reset()

    def reset(self) -> None:
        self.modos: dict[str, dict[str, Any]] = {}
        self.contadores: Counter[str] = Counter()
        self.webhooks: dict[str, deque[dict[str, Any]]] = defaultdict(lambda: deque(maxlen=1000))


estado = Estado()
app = FastAPI(title="mock-server", docs_url=None, redoc_url=None, openapi_url=None)


def _modo_da_requisicao(request: Request, servico: str) -> tuple[str, int]:
    """Decide o modo efetivo e o atraso (ms) do modo lento."""
    modo = request.query_params.get("mock_mode") or request.headers.get("x-mock-mode")
    if modo:
        return modo, LENTO_MS
    fixo = estado.modos.get(servico)
    if not fixo:
        return "normal", LENTO_MS
    if fixo.get("vezes") is not None:
        if fixo["vezes"] <= 0:
            estado.modos.pop(servico, None)
            return "normal", LENTO_MS
        fixo["vezes"] -= 1
    return fixo["modo"], fixo.get("atraso_ms", LENTO_MS)


async def _aplicar_modo(request: Request, servico: str) -> JSONResponse | None:
    """Conta a requisição e aplica o modo de falha; None = seguir com a resposta normal."""
    estado.contadores[servico] += 1
    if LATENCIA_BASE_MS:
        await asyncio.sleep(LATENCIA_BASE_MS / 1000)
    modo, atraso_ms = _modo_da_requisicao(request, servico)
    if modo == "normal":
        return None
    if modo == "lento":
        await asyncio.sleep(atraso_ms / 1000)
        return None
    if modo == "timeout":
        await asyncio.sleep(TIMEOUT_S)
        return JSONResponse({"erro": "timeout simulado"}, status_code=504)
    if re.fullmatch(r"[1-5]\d\d", modo):
        return JSONResponse({"erro": f"falha simulada {modo}"}, status_code=int(modo))
    return JSONResponse({"erro": f"modo desconhecido: {modo}"}, status_code=400)


# --------------------------------------------------------------------------- BrasilAPI


@app.get("/brasilapi/api/cnpj/v1/{cnpj}")
async def brasilapi_cnpj(cnpj: str, request: Request):
    if (falha := await _aplicar_modo(request, "brasilapi-cnpj")) is not None:
        return falha
    cnpj = re.sub(r"[^0-9A-Za-z]", "", cnpj).upper()
    dados = EMPRESAS.get(cnpj)
    if dados is None:
        return JSONResponse(
            {"message": f"CNPJ {cnpj} não encontrado.", "type": "not_found", "name": "NotFoundError"},
            status_code=404,
        )
    return {"cnpj": cnpj, **dados}


@app.get("/brasilapi/api/cep/v2/{cep}")
async def brasilapi_cep(cep: str, request: Request):
    if (falha := await _aplicar_modo(request, "brasilapi-cep")) is not None:
        return falha
    dados = CEPS.get(cep)
    if dados is None:
        return JSONResponse(
            {
                "name": "CepPromiseError",
                "message": "Todos os serviços de CEP retornaram erro.",
                "type": "service_error",
            },
            status_code=404,
        )
    logradouro, bairro, cidade, uf, lat, lon = dados
    coords = {"longitude": lon, "latitude": lat} if lat else {}
    return {
        "cep": cep,
        "state": uf,
        "city": cidade,
        "neighborhood": bairro,
        "street": logradouro,
        "service": "mock",
        "location": {"type": "Point", "coordinates": coords},
    }


@app.get("/brasilapi/api/feriados/v1/{ano}")
async def brasilapi_feriados(ano: int, request: Request):
    if (falha := await _aplicar_modo(request, "brasilapi-feriados")) is not None:
        return falha
    return [{"date": f"{ano}-{dia}", "name": nome, "type": "national"} for dia, nome in FERIADOS_FIXOS]


# --------------------------------------------------------------------------- ViaCEP


@app.get("/viacep/ws/{cep}/json/")
async def viacep(cep: str, request: Request):
    if (falha := await _aplicar_modo(request, "viacep")) is not None:
        return falha
    dados = CEPS.get(cep)
    if dados is None:
        return {"erro": "true"}  # a ViaCEP responde 200 com este corpo para CEP inexistente
    logradouro, bairro, cidade, uf, _, _ = dados
    return {
        "cep": f"{cep[:5]}-{cep[5:]}",
        "logradouro": logradouro,
        "complemento": "",
        "bairro": bairro,
        "localidade": cidade,
        "uf": uf,
        "ibge": "0000000",
        "ddd": "11",
    }


# --------------------------------------------------------------------------- Open-Meteo


@app.get("/openmeteo/v1/forecast")
async def open_meteo(request: Request, latitude: float, longitude: float):
    if (falha := await _aplicar_modo(request, "open-meteo")) is not None:
        return falha
    # Clima determinístico a partir das coordenadas, para os testes serem estáveis.
    temperatura = round(18 + (abs(latitude) * 7 % 12), 1)
    vento = round(5 + (abs(longitude) * 3 % 15), 1)
    codigo = [0, 1, 2, 3, 61, 80][int(abs(latitude * 10)) % 6]
    return {
        "latitude": latitude,
        "longitude": longitude,
        "timezone": "America/Sao_Paulo",
        "current_units": {"temperature_2m": "°C", "wind_speed_10m": "km/h"},
        "current": {
            "time": "2026-12-09T15:00",
            "interval": 900,
            "temperature_2m": temperatura,
            "wind_speed_10m": vento,
            "weather_code": codigo,
        },
    }


# --------------------------------------------------------------------------- webhooks


@app.post("/webhook/{nome}")
async def receber_webhook(nome: str, request: Request):
    if (falha := await _aplicar_modo(request, "webhook")) is not None:
        return falha
    corpo = await request.json()
    estado.webhooks[nome].append(
        {
            "recebido_em": datetime.now(timezone.utc).isoformat(),
            "headers": {
                k: v
                for k, v in request.headers.items()
                if k.lower() in {"content-type", "idempotency-key", "x-hub-evento-id", "x-request-id"}
            },
            "corpo": corpo,
        }
    )
    return {"ok": True}


# --------------------------------------------------------------------------- admin


@app.post("/__admin/modo")
async def definir_modo(request: Request):
    corpo = await request.json()
    servico, modo = corpo.get("servico"), str(corpo.get("modo", "normal"))
    alvos = SERVICOS if servico == "*" else {servico}
    if not alvos <= SERVICOS:
        return JSONResponse({"erro": f"serviço desconhecido: {servico}"}, status_code=400)
    for alvo in alvos:
        if modo == "normal":
            estado.modos.pop(alvo, None)
        else:
            estado.modos[alvo] = {
                "modo": modo,
                "vezes": corpo.get("vezes"),
                "atraso_ms": int(corpo.get("atraso_ms", LENTO_MS)),
            }
    return {"modos": estado.modos}


@app.post("/__admin/reset")
async def reset(request: Request):
    """Volta todos os serviços ao normal. Com ?tudo=1 também zera contadores e webhooks."""
    if request.query_params.get("tudo"):
        estado.reset()
    else:
        estado.modos.clear()
    return {"ok": True}


@app.get("/__admin/contadores")
async def contadores():
    return dict(estado.contadores)


@app.get("/__admin/webhooks/{nome}")
async def webhooks_recebidos(nome: str):
    return {"itens": list(estado.webhooks[nome])}


@app.get("/health")
async def health():
    return {"status": "ok"}


if __name__ == "__main__":
    import argparse

    import uvicorn

    parser = argparse.ArgumentParser(description="Mock das APIs externas do hub")
    parser.add_argument("--host", default=os.getenv("HOST", "127.0.0.1"))
    parser.add_argument("--port", type=int, default=int(os.getenv("PORT", "9000")))
    parser.add_argument("--workers", type=int, default=1)
    args = parser.parse_args()
    uvicorn.run(
        "mock_server:app",
        host=args.host,
        port=args.port,
        workers=args.workers,
        log_level="warning",
        access_log=False,
    )
