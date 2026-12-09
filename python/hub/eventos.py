"""Processamento de eventos: assinatura, idempotência, roteamento, entrega e DLQ."""

from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import os
import uuid
from dataclasses import dataclass
from typing import Any

from .conectores import Conectores
from .consultas import ErroHTTP
from .logs import log
from .metricas import Metricas
from .resiliencia import FalhaConector
from .rotas import ConfigRotas, ErroMapeamento, Rota, assinatura_valida, mapear
from .store import ItemDLQ, Store, agora_iso

LIMITE_CORPO = 256 * 1024
LIMITE_CHAVE = 200


@dataclass
class RespostaPronta:
    """Resposta já serializada (é o que a idempotência guarda e devolve)."""

    status: int
    corpo: bytes
    headers: dict[str, str]


def serializar(dados: Any) -> bytes:
    return json.dumps(dados, ensure_ascii=False, separators=(",", ":")).encode()


class Eventos:
    def __init__(self, rotas: ConfigRotas, conectores: Conectores, store: Store, metricas: Metricas, ttl_idem_s: float):
        self.rotas = rotas
        self.conectores = conectores
        self.store = store
        self.metricas = metricas
        self.ttl_idem_s = ttl_idem_s
        for nome, destino in rotas.destinos.items():
            conectores.registrar_webhook(nome, destino.url, destino.timeout_ms)

    # ------------------------------------------------------------------ entrada

    async def receber(self, origem: str, corpo: bytes, headers: dict[str, str]) -> RespostaPronta:
        config_origem = self.rotas.origens.get(origem)
        if config_origem is None:
            raise ErroHTTP(404, "origem_desconhecida", f"Origem '{origem}' não configurada.")
        if len(corpo) > LIMITE_CORPO:
            raise ErroHTTP(413, "corpo_muito_grande", "O corpo do evento passa de 256 KiB.")

        if (assinatura := config_origem.assinatura) is not None:
            segredo = os.environ.get(assinatura.segredo_env, "")
            if not segredo:
                log(logging.ERROR, "segredo de assinatura ausente", origem=origem, env=assinatura.segredo_env)
                raise ErroHTTP(500, "configuracao_invalida", "Segredo de assinatura não configurado no hub.")
            recebida = headers.get(assinatura.header.lower(), "")
            if not recebida:
                raise ErroHTTP(401, "assinatura_ausente", f"Header {assinatura.header} obrigatório.")
            if not assinatura_valida(corpo, segredo, recebida):
                raise ErroHTTP(401, "assinatura_invalida", "Assinatura HMAC não confere.")

        try:
            evento = json.loads(corpo)
        except (ValueError, UnicodeDecodeError) as exc:
            raise ErroHTTP(400, "evento_invalido", "Corpo não é um JSON válido.") from exc
        if not isinstance(evento, dict) or not isinstance(evento.get("event"), str) or not evento["event"]:
            raise ErroHTTP(400, "evento_invalido", "O evento precisa ser um objeto com o campo 'event' (texto).")

        chave = headers.get("idempotency-key", "").strip()
        if not chave and config_origem.header_idempotencia:
            # ex.: X-Delivery-Id do painel-robos, igual em todas as reentregas
            chave = headers.get(config_origem.header_idempotencia.lower(), "").strip()
        if not chave:
            return await self._processar(origem, evento)
        if len(chave) > LIMITE_CHAVE:
            raise ErroHTTP(400, "idempotency_key_invalida", f"Idempotency-Key passa de {LIMITE_CHAVE} caracteres.")

        chave_store = f"{origem}:{chave}"
        hash_corpo = hashlib.sha256(corpo).hexdigest()
        existente = await self.store.reservar_idempotencia(chave_store, hash_corpo, self.ttl_idem_s)
        if existente is not None:
            if existente.hash_corpo != hash_corpo:
                raise ErroHTTP(422, "idempotency_key_reutilizada", "Idempotency-Key já usada com outro corpo.")
            if existente.status != "concluido" or existente.resposta_corpo is None:
                raise ErroHTTP(409, "requisicao_em_andamento", "Há uma requisição em andamento com esta chave.")
            log(logging.INFO, "idempotencia: resposta reaproveitada", origem=origem, chave=chave)
            return RespostaPronta(
                existente.resposta_status or 200, existente.resposta_corpo, {"Idempotency-Replayed": "true"}
            )
        try:
            resposta = await self._processar(origem, evento)
        except BaseException:
            await self.store.liberar_idempotencia(chave_store)
            raise
        await self.store.concluir_idempotencia(chave_store, resposta.status, resposta.corpo)
        return resposta

    # ------------------------------------------------------------------ roteamento e entrega

    async def _processar(self, origem: str, evento: dict[str, Any]) -> RespostaPronta:
        evento_id = str(uuid.uuid4())
        nome_evento = evento["event"]
        rotas = self.rotas.rotas_para(origem, nome_evento, evento)
        log(logging.INFO, "evento recebido", origem=origem, evento=nome_evento, evento_id=evento_id, rotas=len(rotas))

        tarefas = []
        for rota in rotas:
            try:
                payload: dict[str, Any] | str = mapear(evento, rota.mapeamento)
            except ErroMapeamento as exc:
                payload = str(exc)
            for destino in rota.destinos:
                tarefas.append(self._entregar(evento_id, origem, nome_evento, rota, destino, payload))
        entregas = await asyncio.gather(*tarefas)
        corpo = {"evento_id": evento_id, "origem": origem, "evento": nome_evento, "entregas": list(entregas)}
        return RespostaPronta(200, serializar(corpo), {})

    async def _enviar(self, destino: str, payload: dict[str, Any], evento_id: str, rota: str) -> int:
        conector = self.conectores.webhook(destino)
        headers = {
            "Content-Type": "application/json",
            "X-Hub-Evento-Id": evento_id,
            # permite ao destino descartar duplicatas (ex.: reentrega pela DLQ)
            "Idempotency-Key": f"{evento_id}:{rota}:{destino}",
            **self.rotas.destinos[destino].headers,
        }
        return await conector.post_json(conector.base_url, payload, headers)

    async def _entregar(
        self, evento_id: str, origem: str, evento: str, rota: Rota, destino: str, payload: dict[str, Any] | str
    ) -> dict[str, Any]:
        resultado: dict[str, Any] = {
            "rota": rota.nome,
            "destino": destino,
            "status": "entregue",
            "tentativas": 0,
            "dlq_id": None,
            "erro": None,
        }
        if isinstance(payload, str):
            resultado.update(status="erro_mapeamento", erro=payload)
            self.metricas.entregas.inc(destino=destino, status="erro_mapeamento")
            log(logging.WARNING, "erro de mapeamento", rota=rota.nome, destino=destino, erro=payload)
            return resultado
        try:
            resultado["tentativas"] = await self._enviar(destino, payload, evento_id, rota.nome)
        except FalhaConector as falha:
            item = ItemDLQ(
                id=str(uuid.uuid4()),
                evento_id=evento_id,
                origem=origem,
                evento=evento,
                rota=rota.nome,
                destino=destino,
                payload=payload,
                tentativas=falha.tentativas,
                ultimo_erro=falha.motivo,
            )
            await self.store.adicionar_dlq(item)
            resultado.update(status="dlq", tentativas=falha.tentativas, dlq_id=item.id, erro=falha.motivo)
            self.metricas.entregas.inc(destino=destino, status="dlq")
            log(
                logging.WARNING,
                "entrega enviada para a DLQ",
                rota=rota.nome,
                destino=destino,
                motivo=falha.motivo,
                tentativas=falha.tentativas,
                dlq_id=item.id,
            )
            return resultado
        self.metricas.entregas.inc(destino=destino, status="entregue")
        return resultado

    # ------------------------------------------------------------------ DLQ

    async def listar_dlq(self, status: str | None) -> list[dict[str, Any]]:
        if status in (None, "", "todos"):
            filtro = None
        elif status in ("pendente", "reprocessado"):
            filtro = status
        else:
            raise ErroHTTP(400, "status_invalido", "status deve ser pendente, reprocessado ou todos.")
        return [item.para_json() for item in await self.store.listar_dlq(filtro)]

    async def reprocessar(self, item_id: str) -> dict[str, Any]:
        item = await self.store.obter_dlq(item_id)
        if item is None:
            raise ErroHTTP(404, "dlq_item_nao_encontrado", f"Item {item_id} não está na DLQ.")
        if item.status == "reprocessado":
            raise ErroHTTP(409, "dlq_item_ja_reprocessado", "Este item já foi reentregue.")
        if item.destino not in self.rotas.destinos:
            raise ErroHTTP(409, "destino_desconhecido", f"O destino '{item.destino}' não existe mais no routes.yaml.")
        try:
            tentativas = await self._enviar(item.destino, item.payload, item.evento_id, item.rota)
        except FalhaConector as falha:
            item.tentativas += falha.tentativas
            item.ultimo_erro = falha.motivo
            item.atualizado_em = agora_iso()
            await self.store.atualizar_dlq(item)
            self.metricas.entregas.inc(destino=item.destino, status="dlq")
            raise ErroHTTP(
                502,
                "reentrega_falhou",
                "A reentrega falhou; o item continua pendente.",
                extra={"id": item.id, "motivo": falha.motivo},
            ) from falha
        item.tentativas += tentativas
        item.ultimo_erro = None
        item.status = "reprocessado"
        item.atualizado_em = agora_iso()
        await self.store.atualizar_dlq(item)
        self.metricas.entregas.inc(destino=item.destino, status="reprocessado")
        log(logging.INFO, "item da DLQ reentregue", dlq_id=item.id, destino=item.destino)
        return item.para_json()
