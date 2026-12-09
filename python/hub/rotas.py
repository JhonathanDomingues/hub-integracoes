"""Carga do ``contract/routes.yaml`` e mapeamento de campos.

O mapeamento é declarativo: cada regra escreve um dot-path de saída a partir de um
dot-path de entrada (``de``), de uma constante (``valor``) ou de um ``template``,
com transformações opcionais (``upper``, ``lower``, ``data``). As regras de
conversão para texto e de datas são as mesmas da versão Go, para que o mesmo
evento gere exatamente o mesmo corpo de entrega nas duas implementações.
"""

from __future__ import annotations

import hashlib
import hmac
import json
import os
import re
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Literal

import yaml
from pydantic import BaseModel, ConfigDict, Field, model_validator

_AUSENTE = object()
_VAR_AMBIENTE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}")
_MARCADOR = re.compile(r"\{([^{}]+)\}")
_DATA_ISO = re.compile(
    r"(\d{4})-(\d{2})-(\d{2})"
    r"(?:T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})?)?"
)
_DIRETIVAS_DATA = {"Y", "m", "d", "H", "M", "S", "%"}


class ErroMapeamento(ValueError):
    pass


class ErroConfiguracao(ValueError):
    pass


def expandir_ambiente(texto: str) -> str:
    """Expande ${VAR} e ${VAR:-padrão} (padrão vale para variável ausente ou vazia)."""

    def trocar(m: re.Match[str]) -> str:
        return os.environ.get(m.group(1)) or (m.group(2) or "")

    return _VAR_AMBIENTE.sub(trocar, texto)


# --------------------------------------------------------------------------- modelos do YAML


class _Modelo(BaseModel):
    model_config = ConfigDict(extra="forbid")


class Assinatura(_Modelo):
    tipo: Literal["hmac-sha256"]
    header: str = "X-Signature"
    segredo_env: str


class Origem(_Modelo):
    descricao: str = ""
    assinatura: Assinatura | None = None
    # header usado como chave de idempotência quando não vier Idempotency-Key
    header_idempotencia: str | None = None


class Destino(_Modelo):
    tipo: Literal["webhook"]
    url: str
    timeout_ms: int | None = Field(default=None, gt=0)
    headers: dict[str, str] = Field(default_factory=dict)


class RegraMapeamento(_Modelo):
    para: str
    de: str | None = None
    valor: Any = None
    template: str | None = None
    transformar: Literal["upper", "lower", "data"] | None = None
    formato: str | None = None
    padrao: Any = None

    @model_validator(mode="after")
    def _validar(self) -> "RegraMapeamento":
        fontes = [self.de is not None, "valor" in self.model_fields_set, self.template is not None]
        if sum(fontes) != 1:
            raise ValueError(f"regra '{self.para}': use exatamente um entre 'de', 'valor' e 'template'")
        if self.transformar == "data":
            if not self.formato:
                raise ValueError(f"regra '{self.para}': transformar=data exige 'formato'")
            validar_formato_data(self.formato)
        return self


class Rota(_Modelo):
    nome: str
    origem: str
    evento: str
    destinos: list[str] = Field(min_length=1)
    filtro: dict[str, Any] = Field(default_factory=dict)
    mapeamento: list[RegraMapeamento] = Field(min_length=1)

    def casa(self, origem: str, evento: str, corpo: dict[str, Any]) -> bool:
        if self.origem != origem or self.evento not in (evento, "*"):
            return False
        for caminho, esperado in self.filtro.items():
            valor = obter(corpo, caminho)
            if valor is _AUSENTE or como_texto(valor) != como_texto(esperado):
                return False
        return True


class ConfigRotas(_Modelo):
    versao: int
    origens: dict[str, Origem]
    destinos: dict[str, Destino]
    rotas: list[Rota]

    @model_validator(mode="after")
    def _referencias(self) -> "ConfigRotas":
        nomes: set[str] = set()
        for rota in self.rotas:
            if rota.nome in nomes:
                raise ValueError(f"rota duplicada: {rota.nome}")
            nomes.add(rota.nome)
            if rota.origem not in self.origens:
                raise ValueError(f"rota '{rota.nome}': origem desconhecida '{rota.origem}'")
            for destino in rota.destinos:
                if destino not in self.destinos:
                    raise ValueError(f"rota '{rota.nome}': destino desconhecido '{destino}'")
        return self

    def rotas_para(self, origem: str, evento: str, corpo: dict[str, Any]) -> list[Rota]:
        return [r for r in self.rotas if r.casa(origem, evento, corpo)]


def carregar_rotas(caminho: Path) -> ConfigRotas:
    try:
        bruto = yaml.safe_load(caminho.read_text(encoding="utf-8"))
        config = ConfigRotas.model_validate(bruto)
    except (OSError, yaml.YAMLError, ValueError) as exc:
        raise ErroConfiguracao(f"routes.yaml inválido ({caminho}): {exc}") from exc
    for destino in config.destinos.values():
        destino.url = expandir_ambiente(destino.url)
        destino.headers = {k: expandir_ambiente(v) for k, v in destino.headers.items()}
    return config


# --------------------------------------------------------------------------- assinatura


def assinatura_valida(corpo: bytes, segredo: str, recebida: str) -> bool:
    """Compara o HMAC-SHA256 hex do corpo em tempo constante; aceita o prefixo 'sha256='."""
    recebida = recebida.strip().lower().removeprefix("sha256=")
    esperada = hmac.new(segredo.encode(), corpo, hashlib.sha256).hexdigest()
    return hmac.compare_digest(esperada, recebida)


# --------------------------------------------------------------------------- mapeamento


def obter(dados: Any, caminho: str) -> Any:
    """Lê um dot-path (``run.robot_nome``, ``itens.0.id``); devolve _AUSENTE se não existir."""
    atual = dados
    for parte in caminho.split("."):
        if isinstance(atual, dict) and parte in atual:
            atual = atual[parte]
        elif isinstance(atual, list) and parte.isdigit() and int(parte) < len(atual):
            atual = atual[int(parte)]
        else:
            return _AUSENTE
    return atual


def definir(destino: dict[str, Any], caminho: str, valor: Any) -> None:
    partes = caminho.split(".")
    atual = destino
    for parte in partes[:-1]:
        proximo = atual.setdefault(parte, {})
        if not isinstance(proximo, dict):
            raise ErroMapeamento(f"conflito ao escrever '{caminho}'")
        atual = proximo
    atual[partes[-1]] = valor


def como_texto(valor: Any) -> str:
    """Conversão para texto usada em templates e filtros (idêntica à versão Go)."""
    if valor is None or valor is _AUSENTE:
        return ""
    if isinstance(valor, bool):
        return "true" if valor else "false"
    if isinstance(valor, int):
        return str(valor)
    if isinstance(valor, float):
        return str(int(valor)) if valor.is_integer() else repr(valor)
    if isinstance(valor, str):
        return valor
    return json.dumps(valor, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def validar_formato_data(formato: str) -> None:
    i = 0
    while i < len(formato):
        if formato[i] == "%":
            if i + 1 >= len(formato) or formato[i + 1] not in _DIRETIVAS_DATA:
                raise ValueError(f"formato de data inválido: {formato!r} (use %Y %m %d %H %M %S %%)")
            i += 2
        else:
            i += 1


def formatar_data(valor: Any, formato: str) -> str:
    """Converte uma data ISO 8601 mantendo o fuso original (sem converter para UTC)."""
    if not isinstance(valor, str) or not (m := _DATA_ISO.fullmatch(valor)):
        raise ErroMapeamento(f"data inválida: {valor!r}")
    ano, mes, dia, hora, minuto, segundo, _, fuso = m.groups()
    try:
        dt = datetime(int(ano), int(mes), int(dia), int(hora or 0), int(minuto or 0), int(segundo or 0))
    except ValueError as exc:
        raise ErroMapeamento(f"data inválida: {valor!r}") from exc
    if fuso and fuso != "Z":  # valida o offset, mesmo sem usá-lo na saída
        sinal = 1 if fuso[0] == "+" else -1
        horas, minutos = int(fuso[1:3]), int(fuso[4:6])
        if horas > 23 or minutos > 59:
            raise ErroMapeamento(f"fuso inválido: {valor!r}")
        dt = dt.replace(tzinfo=timezone(sinal * timedelta(hours=horas, minutes=minutos)))
    partes = {"Y": f"{dt.year:04d}", "m": f"{dt.month:02d}", "d": f"{dt.day:02d}",
              "H": f"{dt.hour:02d}", "M": f"{dt.minute:02d}", "S": f"{dt.second:02d}", "%": "%"}
    saida, i = [], 0
    while i < len(formato):
        if formato[i] == "%" and i + 1 < len(formato):
            saida.append(partes[formato[i + 1]])
            i += 2
        else:
            saida.append(formato[i])
            i += 1
    return "".join(saida)


def _transformar(valor: Any, regra: RegraMapeamento) -> Any:
    if valor is None or regra.transformar is None:
        return valor
    if regra.transformar == "upper":
        return como_texto(valor).upper()
    if regra.transformar == "lower":
        return como_texto(valor).lower()
    return formatar_data(valor, regra.formato or "")


def mapear(evento: dict[str, Any], regras: list[RegraMapeamento]) -> dict[str, Any]:
    saida: dict[str, Any] = {}
    for regra in regras:
        if regra.template is not None:
            valor: Any = _MARCADOR.sub(lambda m: como_texto(obter(evento, m.group(1).strip())), regra.template)
            valor = _transformar(valor, regra)
        elif regra.de is not None:
            valor = obter(evento, regra.de)
            if valor is _AUSENTE or valor is None:
                valor = regra.padrao
            else:
                valor = _transformar(valor, regra)
        else:
            valor = regra.valor
        definir(saida, regra.para, valor)
    return saida
