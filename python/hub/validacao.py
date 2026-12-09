"""Validação e normalização de CNPJ, CEP e ano.

O CNPJ segue o cálculo de dígitos verificadores da Receita Federal, inclusive no
formato alfanumérico (IN RFB 2.229/2024): as 12 primeiras posições aceitam 0-9 e
A-Z, cada caractere vale ``ord(c) - 48`` e os dois dígitos verificadores continuam
numéricos. Para CNPJs só com números o resultado é o mesmo do cálculo clássico.
"""

from __future__ import annotations

import re

_PESOS_DV1 = (5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2)
_PESOS_DV2 = (6, *_PESOS_DV1)
_FORMATO_CNPJ = re.compile(r"[0-9A-Z]{12}[0-9]{2}")
_SEPARADORES_CNPJ = re.compile(r"[.\-/\s]")


def _digito(base: str, pesos: tuple[int, ...]) -> str:
    soma = sum((ord(c) - 48) * p for c, p in zip(base, pesos))
    resto = soma % 11
    return "0" if resto < 2 else str(11 - resto)


def normalizar_cnpj(valor: str) -> str | None:
    """Devolve o CNPJ em 14 caracteres maiúsculos, ou None se for inválido."""
    cnpj = _SEPARADORES_CNPJ.sub("", valor).upper()
    if not _FORMATO_CNPJ.fullmatch(cnpj):
        return None
    if len(set(cnpj)) == 1:  # 00000000000000, 11111111111111... passam no cálculo, mas são inválidos
        return None
    dv1 = _digito(cnpj[:12], _PESOS_DV1)
    dv2 = _digito(cnpj[:12] + dv1, _PESOS_DV2)
    return cnpj if cnpj[12:] == dv1 + dv2 else None


def normalizar_cep(valor: str) -> str | None:
    cep = valor.replace("-", "").replace(".", "").strip()
    return cep if len(cep) == 8 and cep.isascii() and cep.isdigit() else None


def validar_ano(valor: str) -> int | None:
    if not (valor.isascii() and valor.isdigit() and len(valor) == 4):
        return None
    ano = int(valor)
    return ano if 1900 <= ano <= 2199 else None
