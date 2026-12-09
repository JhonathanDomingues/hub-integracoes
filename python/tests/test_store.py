"""Contrato da interface de store. Roda em memória sempre e no Postgres se TEST_DATABASE_URL existir."""

import asyncio
import os
import uuid
from pathlib import Path

import pytest

from hub.store import ItemDLQ, StoreMemoria, StorePostgres, criar_store

SCHEMA = Path(__file__).resolve().parents[2] / "contract" / "schema.sql"
PARAMS = ["memory"] + (["postgres"] if os.getenv("TEST_DATABASE_URL") else [])


@pytest.fixture(params=PARAMS)
async def store(request):
    if request.param == "memory":
        s = StoreMemoria()
    else:
        s = StorePostgres(os.environ["TEST_DATABASE_URL"], SCHEMA)
    await s.iniciar()
    yield s
    await s.fechar()


async def test_idempotencia_reserva_conclui_e_expira(store):
    chave = f"teste:{uuid.uuid4()}"
    assert await store.reservar_idempotencia(chave, "h1", 60) is None
    em_andamento = await store.reservar_idempotencia(chave, "h1", 60)
    assert em_andamento.status == "em_andamento"
    await store.concluir_idempotencia(chave, 200, b'{"ok":true}')
    registro = await store.reservar_idempotencia(chave, "h1", 60)
    assert (registro.status, registro.resposta_status, registro.resposta_corpo) == ("concluido", 200, b'{"ok":true}')

    curta = f"teste:{uuid.uuid4()}"
    assert await store.reservar_idempotencia(curta, "h", 0.05) is None
    await asyncio.sleep(0.1)
    assert await store.reservar_idempotencia(curta, "h2", 60) is None  # expirada: pode ser reservada de novo


async def test_idempotencia_liberar(store):
    chave = f"teste:{uuid.uuid4()}"
    await store.reservar_idempotencia(chave, "h", 60)
    await store.liberar_idempotencia(chave)
    assert await store.reservar_idempotencia(chave, "h", 60) is None


async def test_dlq(store):
    item = ItemDLQ(
        id=str(uuid.uuid4()), evento_id="e", origem="o", evento="ev", rota="r", destino="d",
        payload={"text": "olá"}, tentativas=3, ultimo_erro="http_500",
    )
    await store.adicionar_dlq(item)
    lido = await store.obter_dlq(item.id)
    assert lido.payload == {"text": "olá"} and lido.status == "pendente"
    assert item.id in [i.id for i in await store.listar_dlq("pendente")]
    lido.status, lido.tentativas, lido.ultimo_erro = "reprocessado", 4, None
    await store.atualizar_dlq(lido)
    assert (await store.obter_dlq(item.id)).status == "reprocessado"
    assert item.id not in [i.id for i in await store.listar_dlq("pendente")]
    assert await store.obter_dlq("nao-existe") is None


def test_criar_store():
    assert criar_store("memory", "", SCHEMA).nome == "memory"
    with pytest.raises(ValueError):
        criar_store("postgres", "", SCHEMA)
    with pytest.raises(ValueError):
        criar_store("redis", "", SCHEMA)
