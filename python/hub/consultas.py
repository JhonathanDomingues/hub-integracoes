"""Consultas e agregação: /empresas/{cnpj}, /cep/{cep} e /feriados/{ano}.

A parte interessante é a corrida de CEP: BrasilAPI e ViaCEP são chamadas em
paralelo e o primeiro **sucesso** vence (uma falha rápida não vence, só tira a
fonte da disputa). Na agregação, a chamada da BrasilAPI continua mesmo se a
ViaCEP vencer, porque só ela traz coordenadas para buscar o clima.
"""

from __future__ import annotations

import asyncio
import math
from dataclasses import dataclass, field
from typing import Any

from .conectores import (
    BrasilApiCep,
    BrasilApiCnpj,
    Conectores,
    OpenMeteoAtual,
    ViaCep,
    validar_modelo,
)
from .resiliencia import CircuitoAberto, FalhaConector
from .validacao import normalizar_cep, normalizar_cnpj, validar_ano

FONTE_CNPJ, FONTE_BRASILAPI_CEP, FONTE_VIACEP, FONTE_CLIMA = "brasilapi:cnpj", "brasilapi:cep", "viacep", "open-meteo"

DESCRICOES_WMO: dict[int, str] = {
    0: "céu limpo",
    1: "predominantemente limpo",
    2: "parcialmente nublado",
    3: "nublado",
    45: "neblina",
    48: "neblina",
    **dict.fromkeys((51, 53, 55, 56, 57), "garoa"),
    **dict.fromkeys((61, 63, 65, 66, 67), "chuva"),
    **dict.fromkeys((71, 73, 75, 77), "neve"),
    **dict.fromkeys((80, 81, 82), "pancadas de chuva"),
    **dict.fromkeys((85, 86), "pancadas de neve"),
    95: "trovoada",
    96: "trovoada com granizo",
    99: "trovoada com granizo",
}


class ErroHTTP(Exception):
    """Erro de negócio que vira resposta JSON ``{"erro", "mensagem", ...}``."""

    def __init__(
        self,
        status: int,
        erro: str,
        mensagem: str,
        *,
        extra: dict[str, Any] | None = None,
        headers: dict[str, str] | None = None,
    ) -> None:
        super().__init__(mensagem)
        self.status, self.erro, self.mensagem = status, erro, mensagem
        self.extra = extra or {}
        self.headers = headers or {}

    def corpo(self) -> dict[str, Any]:
        return {"erro": self.erro, "mensagem": self.mensagem, **self.extra}


def fonte_indisponivel(fonte: str, falha: FalhaConector) -> ErroHTTP:
    headers = {}
    if isinstance(falha, CircuitoAberto):
        headers["Retry-After"] = str(max(1, math.ceil(falha.segundos_restantes)))
    return ErroHTTP(
        503,
        "fonte_indisponivel",
        f"A fonte {fonte} está indisponível ({falha.motivo}).",
        extra={"fonte": fonte, "motivo": falha.motivo},
        headers=headers,
    )


def _txt(valor: Any) -> str | None:
    if valor is None:
        return None
    texto = str(valor).strip()
    return texto or None


def _coord(valor: Any) -> float | None:
    try:
        numero = float(valor)
    except (TypeError, ValueError):
        return None
    return numero if math.isfinite(numero) else None


def _fmt_coord(valor: float) -> str:
    return repr(valor)


@dataclass
class ResultadoCorrida:
    fonte: str | None = None
    endereco: dict[str, Any] | None = None
    erros: dict[str, str] = field(default_factory=dict)
    nao_encontrado: set[str] = field(default_factory=set)


class Consultas:
    def __init__(self, conectores: Conectores) -> None:
        self.c = conectores

    # ------------------------------------------------------------------ fontes de CEP

    async def _cep_brasilapi(self, cep: str, ler_cache: bool) -> dict[str, Any] | None:
        resposta = await self.c.brasilapi.get_json(f"/cep/v2/{cep}", ler_cache=ler_cache)
        return self._de_brasilapi(resposta.dados) if resposta.status == 200 else None

    @staticmethod
    def _de_brasilapi(dados: Any) -> dict[str, Any]:
        modelo: BrasilApiCep = validar_modelo(BrasilApiCep, dados)
        coords = (modelo.location or {}).get("coordinates") or {}
        lat, lon = _coord(coords.get("latitude")), _coord(coords.get("longitude"))
        if lat is None or lon is None:
            lat = lon = None
        return {
            "cep": normalizar_cep(modelo.cep) or modelo.cep,
            "logradouro": _txt(modelo.street),
            "bairro": _txt(modelo.neighborhood),
            "municipio": _txt(modelo.city),
            "uf": _txt(modelo.state),
            "latitude": lat,
            "longitude": lon,
            "fonte": FONTE_BRASILAPI_CEP,
        }

    async def _cep_viacep(self, cep: str, ler_cache: bool) -> dict[str, Any] | None:
        resposta = await self.c.viacep.get_json(f"/{cep}/json/", ler_cache=ler_cache)
        return self._de_viacep(resposta.dados, cep) if resposta.status == 200 else None

    @staticmethod
    def _de_viacep(dados: Any, cep: str) -> dict[str, Any] | None:
        modelo: ViaCep = validar_modelo(ViaCep, dados)
        if modelo.erro in (True, "true"):  # a ViaCEP devolve 200 + {"erro": "true"} para CEP inexistente
            return None
        return {
            "cep": normalizar_cep(modelo.cep or "") or cep,
            "logradouro": _txt(modelo.logradouro),
            "bairro": _txt(modelo.bairro),
            "municipio": _txt(modelo.localidade),
            "uf": _txt(modelo.uf),
            "latitude": None,
            "longitude": None,
            "fonte": FONTE_VIACEP,
        }

    def _cep_em_cache(self, cep: str) -> dict[str, Any] | None:
        """Atalho para não disparar a corrida quando uma das fontes já está em cache."""
        if (r := self.c.brasilapi.em_cache(f"/cep/v2/{cep}")) is not None:
            return self._de_brasilapi(r.dados)
        if (r := self.c.viacep.em_cache(f"/{cep}/json/")) is not None:
            return self._de_viacep(r.dados, cep)
        return None

    @staticmethod
    async def _primeiro_sucesso(tarefas: dict[str, asyncio.Task]) -> ResultadoCorrida:
        """Espera até o primeiro sucesso; falhas e 'não encontrado' só tiram a fonte da disputa."""
        resultado = ResultadoCorrida()
        fonte_de = {tarefa: fonte for fonte, tarefa in tarefas.items()}
        pendentes = set(tarefas.values())
        while pendentes:
            prontas, pendentes = await asyncio.wait(pendentes, return_when=asyncio.FIRST_COMPLETED)
            # ordem estável quando duas terminam no mesmo ciclo do loop
            for tarefa in sorted(prontas, key=lambda t: list(tarefas).index(fonte_de[t])):
                fonte = fonte_de[tarefa]
                try:
                    endereco = tarefa.result()
                except FalhaConector as falha:
                    resultado.erros[fonte] = falha.motivo
                    continue
                if endereco is None:
                    resultado.nao_encontrado.add(fonte)
                elif resultado.endereco is None:
                    resultado.fonte, resultado.endereco = fonte, endereco
            if resultado.endereco is not None:
                return resultado
        return resultado

    # ------------------------------------------------------------------ /cep/{cep}

    async def cep(self, valor: str, ler_cache: bool = True) -> dict[str, Any]:
        cep = normalizar_cep(valor)
        if cep is None:
            raise ErroHTTP(400, "cep_invalido", "CEP deve ter 8 dígitos.")
        if ler_cache and (guardado := self._cep_em_cache(cep)) is not None:
            return guardado
        tarefas = {
            FONTE_BRASILAPI_CEP: asyncio.create_task(self._cep_brasilapi(cep, ler_cache)),
            FONTE_VIACEP: asyncio.create_task(self._cep_viacep(cep, ler_cache)),
        }
        try:
            corrida = await self._primeiro_sucesso(tarefas)
        finally:
            for tarefa in tarefas.values():
                tarefa.cancel()
        if corrida.endereco is not None:
            return corrida.endereco
        if corrida.nao_encontrado:
            raise ErroHTTP(404, "cep_nao_encontrado", f"CEP {cep} não encontrado.")
        fonte = FONTE_BRASILAPI_CEP if FONTE_BRASILAPI_CEP in corrida.erros else FONTE_VIACEP
        raise ErroHTTP(
            503,
            "fonte_indisponivel",
            "Nenhuma fonte de CEP respondeu.",
            extra={"fonte": fonte, "motivo": corrida.erros[fonte]},
        )

    # ------------------------------------------------------------------ /feriados/{ano}

    async def feriados(self, valor: str, ler_cache: bool = True) -> dict[str, Any]:
        ano = validar_ano(valor)
        if ano is None:
            raise ErroHTTP(400, "ano_invalido", "Ano deve estar entre 1900 e 2199.")
        try:
            resposta = await self.c.brasilapi.get_json(f"/feriados/v1/{ano}", ler_cache=ler_cache)
        except FalhaConector as falha:
            raise fonte_indisponivel("brasilapi:feriados", falha) from falha
        if resposta.status != 200 or not isinstance(resposta.dados, list):
            raise ErroHTTP(404, "nao_encontrado", f"Sem feriados para {ano}.")
        feriados = [
            {"data": str(item.get("date")), "nome": str(item.get("name")), "tipo": str(item.get("type", "national"))}
            for item in resposta.dados
            if isinstance(item, dict)
        ]
        return {"ano": ano, "feriados": feriados, "fonte": "brasilapi"}

    # ------------------------------------------------------------------ clima

    async def _clima(self, lat: float, lon: float, ler_cache: bool) -> dict[str, Any]:
        params = {
            "latitude": _fmt_coord(lat),
            "longitude": _fmt_coord(lon),
            "current": "temperature_2m,wind_speed_10m,weather_code",
            "timezone": "America/Sao_Paulo",
        }
        resposta = await self.c.openmeteo.get_json("/forecast", params, ler_cache=ler_cache)
        if resposta.status != 200 or not isinstance(resposta.dados, dict):
            raise FalhaConector("resposta_invalida", transitoria=False)
        atual: OpenMeteoAtual = validar_modelo(OpenMeteoAtual, resposta.dados.get("current"))
        return {
            "temperatura_c": atual.temperature_2m,
            "vento_kmh": atual.wind_speed_10m,
            "codigo_tempo": atual.weather_code,
            "descricao": DESCRICOES_WMO.get(atual.weather_code, "desconhecido"),
            "horario": atual.time,
            "fonte": FONTE_CLIMA,
        }

    # ------------------------------------------------------------------ /empresas/{cnpj}

    async def empresa(self, valor: str, ler_cache: bool = True) -> dict[str, Any]:
        cnpj = normalizar_cnpj(valor)
        if cnpj is None:
            raise ErroHTTP(400, "cnpj_invalido", "CNPJ inválido (formato ou dígitos verificadores).")

        try:
            resposta = await self.c.brasilapi.get_json(f"/cnpj/v1/{cnpj}", ler_cache=ler_cache)
        except FalhaConector as falha:
            raise fonte_indisponivel(FONTE_CNPJ, falha) from falha
        if resposta.status == 404:
            raise ErroHTTP(404, "cnpj_nao_encontrado", f"CNPJ {cnpj} não encontrado.")
        try:
            dados: BrasilApiCnpj = validar_modelo(BrasilApiCnpj, resposta.dados)
        except FalhaConector as falha:
            raise fonte_indisponivel(FONTE_CNPJ, falha) from falha

        fontes = [FONTE_CNPJ]
        erros: list[dict[str, str]] = []
        endereco_cnpj = {
            "cep": normalizar_cep(dados.cep or ""),
            "logradouro": _txt(" ".join(filter(None, [dados.descricao_tipo_de_logradouro, dados.logradouro]))),
            "bairro": _txt(dados.bairro),
            "municipio": _txt(dados.municipio),
            "uf": _txt(dados.uf),
            "latitude": None,
            "longitude": None,
            "fonte": FONTE_CNPJ,
        }
        endereco, clima = endereco_cnpj, None
        cep = endereco_cnpj["cep"]

        if cep is not None:
            endereco, clima = await self._endereco_e_clima(cep, ler_cache, endereco_cnpj, fontes, erros)

        endereco = {**endereco, "numero": _txt(dados.numero), "complemento": _txt(dados.complemento)}
        return {
            "cnpj": cnpj,
            "razao_social": dados.razao_social,
            "nome_fantasia": _txt(dados.nome_fantasia),
            "situacao": _txt(dados.descricao_situacao_cadastral) or "DESCONHECIDA",
            "endereco": endereco,
            "clima": clima,
            "fontes": fontes,
            "erros": erros,
            "parcial": bool(erros),
        }

    async def _endereco_e_clima(
        self,
        cep: str,
        ler_cache: bool,
        endereco_cnpj: dict[str, Any],
        fontes: list[str],
        erros: list[dict[str, str]],
    ) -> tuple[dict[str, Any], dict[str, Any] | None]:
        tarefa_brasilapi = asyncio.create_task(self._cep_brasilapi(cep, ler_cache))
        tarefas: dict[str, asyncio.Task] = {FONTE_BRASILAPI_CEP: tarefa_brasilapi}
        # Com a BrasilAPI em cache a corrida já está decidida; não gasta chamada na ViaCEP.
        if not (ler_cache and self.c.brasilapi.em_cache(f"/cep/v2/{cep}") is not None):
            tarefas[FONTE_VIACEP] = asyncio.create_task(self._cep_viacep(cep, ler_cache))

        async def clima_pelas_coordenadas() -> tuple[dict[str, Any] | None, str | None]:
            """Espera as coordenadas da BrasilAPI (vença ela a corrida ou não) e busca o clima."""
            try:
                endereco_brasilapi = await tarefa_brasilapi
            except FalhaConector:
                return None, None
            if not endereco_brasilapi or endereco_brasilapi["latitude"] is None:
                return None, None
            try:
                clima = await self._clima(endereco_brasilapi["latitude"], endereco_brasilapi["longitude"], ler_cache)
            except FalhaConector as falha:
                return None, falha.motivo
            return clima, None

        tarefa_clima = asyncio.create_task(clima_pelas_coordenadas())
        try:
            corrida = await self._primeiro_sucesso(tarefas)
            if corrida.fonte == FONTE_BRASILAPI_CEP and FONTE_VIACEP in tarefas:
                tarefas[FONTE_VIACEP].cancel()  # perdeu a corrida
            clima, erro_clima = await tarefa_clima  # também garante que a BrasilAPI terminou
        finally:
            for tarefa in (*tarefas.values(), tarefa_clima):
                tarefa.cancel()

        # resultado da BrasilAPI CEP (sempre aguardado, por causa das coordenadas)
        endereco_brasilapi: dict[str, Any] | None = None
        erro_brasilapi = None
        if not tarefa_brasilapi.cancelled():
            if isinstance(tarefa_brasilapi.exception(), FalhaConector):
                erro_brasilapi = tarefa_brasilapi.exception().motivo
            elif tarefa_brasilapi.exception() is None:
                endereco_brasilapi = tarefa_brasilapi.result()

        if corrida.endereco is not None:
            endereco = dict(corrida.endereco)
            fontes.append(corrida.fonte)
            if corrida.fonte == FONTE_VIACEP and endereco_brasilapi and endereco_brasilapi["latitude"] is not None:
                endereco["latitude"] = endereco_brasilapi["latitude"]
                endereco["longitude"] = endereco_brasilapi["longitude"]
                fontes.append(FONTE_BRASILAPI_CEP)
        else:
            endereco = endereco_cnpj

        if erro_brasilapi:
            erros.append({"fonte": FONTE_BRASILAPI_CEP, "motivo": erro_brasilapi})
        if corrida.endereco is None and FONTE_VIACEP in corrida.erros:
            erros.append({"fonte": FONTE_VIACEP, "motivo": corrida.erros[FONTE_VIACEP]})
        if clima is not None:
            fontes.append(FONTE_CLIMA)
        if erro_clima:
            erros.append({"fonte": FONTE_CLIMA, "motivo": erro_clima})
        return endereco, clima
