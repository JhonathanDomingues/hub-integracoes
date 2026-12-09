"""Persistência de idempotência e DLQ.

Duas implementações da mesma interface:

- ``StoreMemoria`` (padrão, usada nos testes): dicionários protegidos pelo event loop.
- ``StorePostgres`` (``STORE=postgres``): tabelas de ``contract/schema.sql``, o mesmo
  esquema usado pela versão Go.

Cache e circuit breakers ficam fora do store de propósito: são estado local de cada
instância (perder no restart é aceitável; compartilhar custaria uma ida ao banco por chamada).
"""

from __future__ import annotations

import json
import time
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Protocol


def agora_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def _data(texto: str) -> datetime:
    return datetime.fromisoformat(texto.replace("Z", "+00:00"))


def _iso(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


@dataclass
class RegistroIdempotencia:
    hash_corpo: str
    status: str  # em_andamento | concluido
    resposta_status: int | None = None
    resposta_corpo: bytes | None = None


@dataclass
class ItemDLQ:
    id: str
    evento_id: str
    origem: str
    evento: str
    rota: str
    destino: str
    payload: dict[str, Any]
    tentativas: int
    ultimo_erro: str | None
    status: str = "pendente"
    criado_em: str = field(default_factory=agora_iso)
    atualizado_em: str = field(default_factory=agora_iso)

    def para_json(self) -> dict[str, Any]:
        return dict(self.__dict__)


class Store(Protocol):
    nome: str

    async def iniciar(self) -> None: ...
    async def fechar(self) -> None: ...
    async def saudavel(self) -> bool: ...

    async def reservar_idempotencia(self, chave: str, hash_corpo: str, ttl_s: float) -> RegistroIdempotencia | None:
        """Reserva a chave. Devolve None se a reserva foi feita agora; senão, o registro existente."""

    async def concluir_idempotencia(self, chave: str, status: int, corpo: bytes) -> None: ...
    async def liberar_idempotencia(self, chave: str) -> None: ...

    async def adicionar_dlq(self, item: ItemDLQ) -> None: ...
    async def listar_dlq(self, status: str | None) -> list[ItemDLQ]: ...
    async def obter_dlq(self, item_id: str) -> ItemDLQ | None: ...
    async def atualizar_dlq(self, item: ItemDLQ) -> None: ...


# --------------------------------------------------------------------------- memória


class StoreMemoria:
    nome = "memory"

    def __init__(self, relogio=time.monotonic) -> None:
        self._relogio = relogio
        self._idem: dict[str, tuple[float, RegistroIdempotencia]] = {}
        self._dlq: dict[str, ItemDLQ] = {}

    async def iniciar(self) -> None:
        return None

    async def fechar(self) -> None:
        return None

    async def saudavel(self) -> bool:
        return True

    async def reservar_idempotencia(self, chave: str, hash_corpo: str, ttl_s: float) -> RegistroIdempotencia | None:
        agora = self._relogio()
        existente = self._idem.get(chave)
        if existente is not None and existente[0] > agora:
            return existente[1]
        if len(self._idem) > 10_000:  # limpeza oportunista das chaves expiradas
            self._idem = {k: v for k, v in self._idem.items() if v[0] > agora}
        self._idem[chave] = (agora + ttl_s, RegistroIdempotencia(hash_corpo, "em_andamento"))
        return None

    async def concluir_idempotencia(self, chave: str, status: int, corpo: bytes) -> None:
        if (item := self._idem.get(chave)) is not None:
            registro = item[1]
            registro.status, registro.resposta_status, registro.resposta_corpo = "concluido", status, corpo

    async def liberar_idempotencia(self, chave: str) -> None:
        self._idem.pop(chave, None)

    async def adicionar_dlq(self, item: ItemDLQ) -> None:
        self._dlq[item.id] = item

    async def listar_dlq(self, status: str | None) -> list[ItemDLQ]:
        itens = [i for i in self._dlq.values() if status is None or i.status == status]
        return sorted(itens, key=lambda i: (i.criado_em, i.id))

    async def obter_dlq(self, item_id: str) -> ItemDLQ | None:
        return self._dlq.get(item_id)

    async def atualizar_dlq(self, item: ItemDLQ) -> None:
        self._dlq[item.id] = item


# --------------------------------------------------------------------------- Postgres


class StorePostgres:
    nome = "postgres"

    def __init__(self, dsn: str, schema_sql: Path) -> None:
        self._dsn = dsn
        self._schema_sql = schema_sql
        self._pool: Any = None

    async def iniciar(self) -> None:
        from psycopg_pool import AsyncConnectionPool  # import tardio: só exigido com STORE=postgres

        self._pool = AsyncConnectionPool(self._dsn, min_size=1, max_size=10, open=False)
        await self._pool.open(wait=True, timeout=15)
        async with self._pool.connection() as conn:
            await conn.execute(self._schema_sql.read_text(encoding="utf-8"))

    async def fechar(self) -> None:
        if self._pool is not None:
            await self._pool.close()

    async def saudavel(self) -> bool:
        try:
            async with self._pool.connection(timeout=2) as conn:
                await conn.execute("SELECT 1")
            return True
        except Exception:
            return False

    async def reservar_idempotencia(self, chave: str, hash_corpo: str, ttl_s: float) -> RegistroIdempotencia | None:
        async with self._pool.connection() as conn:
            # Insere ou "toma" uma chave expirada; se a linha voltar, a reserva é nossa.
            cur = await conn.execute(
                """
                INSERT INTO idempotencia (chave, hash_corpo, status, expira_em)
                VALUES (%s, %s, 'em_andamento', now() + make_interval(secs => %s))
                ON CONFLICT (chave) DO UPDATE
                   SET hash_corpo = EXCLUDED.hash_corpo, status = 'em_andamento',
                       resposta_status = NULL, resposta_corpo = NULL,
                       criado_em = now(), expira_em = EXCLUDED.expira_em
                 WHERE idempotencia.expira_em <= now()
                RETURNING chave
                """,
                (chave, hash_corpo, ttl_s),
            )
            if await cur.fetchone() is not None:
                return None
            cur = await conn.execute(
                "SELECT hash_corpo, status, resposta_status, resposta_corpo FROM idempotencia WHERE chave = %s",
                (chave,),
            )
            linha = await cur.fetchone()
        if linha is None:  # expirou e foi removida entre as duas consultas: trate como em andamento
            return RegistroIdempotencia(hash_corpo, "em_andamento")
        corpo = linha[3].encode() if linha[3] is not None else None
        return RegistroIdempotencia(linha[0], linha[1], linha[2], corpo)

    async def concluir_idempotencia(self, chave: str, status: int, corpo: bytes) -> None:
        async with self._pool.connection() as conn:
            await conn.execute(
                "UPDATE idempotencia SET status = 'concluido', resposta_status = %s, resposta_corpo = %s WHERE chave = %s",
                (status, corpo.decode(), chave),
            )

    async def liberar_idempotencia(self, chave: str) -> None:
        async with self._pool.connection() as conn:
            await conn.execute("DELETE FROM idempotencia WHERE chave = %s AND status = 'em_andamento'", (chave,))

    async def adicionar_dlq(self, item: ItemDLQ) -> None:
        async with self._pool.connection() as conn:
            await conn.execute(
                """
                INSERT INTO dlq (id, evento_id, origem, evento, rota, destino, payload, tentativas,
                                 ultimo_erro, status, criado_em, atualizado_em)
                VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)
                """,
                (
                    item.id, item.evento_id, item.origem, item.evento, item.rota, item.destino,
                    json.dumps(item.payload, ensure_ascii=False), item.tentativas, item.ultimo_erro,
                    item.status, _data(item.criado_em), _data(item.atualizado_em),
                ),
            )

    _COLUNAS = (
        "id, evento_id, origem, evento, rota, destino, payload, tentativas, ultimo_erro, status, criado_em, atualizado_em"
    )

    @staticmethod
    def _item(linha: tuple) -> ItemDLQ:
        return ItemDLQ(
            id=linha[0], evento_id=linha[1], origem=linha[2], evento=linha[3], rota=linha[4], destino=linha[5],
            payload=json.loads(linha[6]), tentativas=linha[7], ultimo_erro=linha[8], status=linha[9],
            criado_em=_iso(linha[10]), atualizado_em=_iso(linha[11]),
        )

    async def listar_dlq(self, status: str | None) -> list[ItemDLQ]:
        async with self._pool.connection() as conn:
            if status is None:
                cur = await conn.execute(f"SELECT {self._COLUNAS} FROM dlq ORDER BY criado_em, id LIMIT 1000")
            else:
                cur = await conn.execute(
                    f"SELECT {self._COLUNAS} FROM dlq WHERE status = %s ORDER BY criado_em, id LIMIT 1000", (status,)
                )
            return [self._item(linha) for linha in await cur.fetchall()]

    async def obter_dlq(self, item_id: str) -> ItemDLQ | None:
        async with self._pool.connection() as conn:
            cur = await conn.execute(f"SELECT {self._COLUNAS} FROM dlq WHERE id = %s", (item_id,))
            linha = await cur.fetchone()
        return self._item(linha) if linha else None

    async def atualizar_dlq(self, item: ItemDLQ) -> None:
        async with self._pool.connection() as conn:
            await conn.execute(
                "UPDATE dlq SET tentativas = %s, ultimo_erro = %s, status = %s, atualizado_em = %s WHERE id = %s",
                (item.tentativas, item.ultimo_erro, item.status, _data(item.atualizado_em), item.id),
            )


def criar_store(tipo: str, database_url: str, schema_sql: Path) -> Store:
    if tipo == "memory":
        return StoreMemoria()
    if tipo == "postgres":
        if not database_url:
            raise ValueError("STORE=postgres exige DATABASE_URL")
        return StorePostgres(database_url, schema_sql)
    raise ValueError(f"STORE desconhecido: {tipo!r} (use memory ou postgres)")
