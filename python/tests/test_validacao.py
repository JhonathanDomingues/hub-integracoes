import pytest

from hub.validacao import normalizar_cep, normalizar_cnpj, validar_ano


@pytest.mark.parametrize(
    "entrada, esperado",
    [
        ("12345678000195", "12345678000195"),
        ("12.345.678/0001-95", "12345678000195"),
        ("11.222.333/0001-81", "11222333000181"),
        ("12.ABC.345/01DE-35", "12ABC34501DE35"),  # exemplo oficial de CNPJ alfanumérico
        ("12abc34501de35", "12ABC34501DE35"),
    ],
)
def test_cnpj_valido(entrada, esperado):
    assert normalizar_cnpj(entrada) == esperado


@pytest.mark.parametrize(
    "entrada",
    [
        "12345678000194",  # DV errado
        "12345678000159",  # DVs trocados
        "00000000000000",  # todos iguais passam no cálculo, mas são inválidos
        "11111111111111",
        "1234567800019",  # curto
        "123456780001955",  # longo
        "12ABC34501DE3X",  # DV não numérico
        "12ABC34501DE36",
        "",
        "abc",
    ],
)
def test_cnpj_invalido(entrada):
    assert normalizar_cnpj(entrada) is None


@pytest.mark.parametrize("entrada, esperado", [("01310-100", "01310100"), ("01310100", "01310100"), ("0131010", None), ("abcdefgh", None), ("０１３１０１００", None)])
def test_cep(entrada, esperado):
    assert normalizar_cep(entrada) == esperado


@pytest.mark.parametrize("entrada, esperado", [("2026", 2026), ("1900", 1900), ("2199", 2199), ("1899", None), ("2200", None), ("20a6", None), ("026", None)])
def test_ano(entrada, esperado):
    assert validar_ano(entrada) == esperado
