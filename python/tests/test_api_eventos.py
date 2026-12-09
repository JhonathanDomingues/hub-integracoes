import json

import httpx

from conftest import assinar, corpo_enviado, evento_run

URL = "/eventos/painel-robos"


def enviar(cliente, corpo: bytes, chave: str | None = None, assinatura: str | None = None):
    headers = {"Content-Type": "application/json", "X-Signature": assinatura or assinar(corpo)}
    if chave:
        headers["Idempotency-Key"] = chave
    return cliente.post(URL, content=corpo, headers=headers)


def test_evento_do_painel_vira_mensagem_de_chat(cliente, externos):
    r = enviar(cliente, evento_run())
    assert r.status_code == 200, r.text
    corpo = r.json()
    assert [(e["rota"], e["destino"], e["status"]) for e in corpo["entregas"]] == [
        ("robos-fim-execucao-chat", "chat-notificacoes", "entregue"),
        ("robos-fim-execucao-auditoria", "auditoria", "entregue"),
    ]
    assert corpo_enviado(externos["chat"]) == {"text": "Robô Coletor Diário terminou com status success (42 itens)"}
    assert corpo_enviado(externos["auditoria"]) == {
        "tipo": "execucao_robo",
        "execucao": {
            "id": "run-1",
            "entrega_id": "entrega-1",
            "robo": "COLETOR DIÁRIO",
            "status": "success",
            "itens": 42,
            "duracao_ms": 330000,
            "inicio": "09/12/2026 11:00:00",
            "fim": "09/12/2026 11:05:30",
            "erro": None,
        },
    }
    pedido = externos["chat"].calls.last.request
    assert pedido.headers["Idempotency-Key"] == f"{corpo['evento_id']}:robos-fim-execucao-chat:chat-notificacoes"


def test_filtro_gera_alerta_so_em_falha(cliente, externos):
    corpo = enviar(cliente, evento_run(status="failed")).json()
    assert [e["rota"] for e in corpo["entregas"]] == [
        "robos-fim-execucao-chat",
        "robos-fim-execucao-auditoria",
        "robos-falha-alerta",
    ]
    textos = [json.loads(c.request.content)["text"] for c in externos["chat"].calls]
    assert "ALERTA: Coletor Diário falhou: captcha" in textos


def test_assinatura(cliente, externos):
    corpo = evento_run()
    r = cliente.post(URL, content=corpo)
    assert r.status_code == 401 and r.json()["erro"] == "assinatura_ausente"
    r = enviar(cliente, corpo, assinatura=assinar(corpo, "outro-segredo"))
    assert r.status_code == 401 and r.json()["erro"] == "assinatura_invalida"
    assert enviar(cliente, corpo, assinatura="sha256=" + assinar(corpo)).status_code == 200
    assert externos["chat"].call_count == 1


def test_validacoes_de_entrada(cliente):
    assert cliente.post("/eventos/desconhecida", content=b"{}").json()["erro"] == "origem_desconhecida"
    for corpo in (b"nao-json", b"[]", b'{"sem":"event"}', b'{"event":"x"} lixo'):
        r = enviar(cliente, corpo)
        assert r.status_code == 400 and r.json()["erro"] == "evento_invalido"
    grande = b'{"event":"x","p":"' + b"a" * 300_000 + b'"}'
    assert enviar(cliente, grande).status_code == 413


def test_evento_sem_rota(cliente, externos):
    corpo = json.dumps({"event": "run.started", "run": {}}).encode()
    assert enviar(cliente, corpo).json()["entregas"] == []
    assert externos["chat"].call_count == 0


def test_origem_sem_assinatura(cliente, externos):
    corpo = {"event": "pedido.criado", "pedido": {"numero": 10}, "cliente": {"nome": "Ana"}}
    r = cliente.post("/eventos/sistema-legado", json=corpo)
    assert r.json()["entregas"][0]["status"] == "entregue"
    assert corpo_enviado(externos["auditoria"]) == {"tipo": "pedido", "pedido": {"id": 10, "cliente": "ANA"}}


def test_idempotencia(cliente, externos):
    corpo = evento_run()
    primeira = enviar(cliente, corpo, chave="chave-1")
    segunda = enviar(cliente, corpo, chave="chave-1")
    assert segunda.status_code == 200
    assert segunda.content == primeira.content  # mesma resposta, mesmo evento_id
    assert segunda.headers["Idempotency-Replayed"] == "true"
    assert externos["chat"].call_count == 1  # não reentregou

    outro = enviar(cliente, evento_run(itens=1), chave="chave-1")
    assert outro.status_code == 422 and outro.json()["erro"] == "idempotency_key_reutilizada"
    assert enviar(cliente, corpo, chave="chave-2").json()["evento_id"] != primeira.json()["evento_id"]
    assert enviar(cliente, corpo, chave="x" * 201).status_code == 400


def test_x_delivery_id_vale_como_chave_de_idempotencia(cliente, externos):
    """O painel-robos repete o mesmo X-Delivery-Id nas reentregas e não manda Idempotency-Key."""
    corpo = evento_run(entrega="d-1")
    headers = {"Content-Type": "application/json", "X-Signature": assinar(corpo), "X-Delivery-Id": "d-1"}
    primeira = cliente.post(URL, content=corpo, headers=headers)
    segunda = cliente.post(URL, content=corpo, headers=headers)
    assert segunda.content == primeira.content
    assert segunda.headers["Idempotency-Replayed"] == "true"
    assert externos["chat"].call_count == 1
    # Idempotency-Key, quando vem, tem precedência
    terceira = cliente.post(URL, content=corpo, headers={**headers, "Idempotency-Key": "outra"})
    assert "Idempotency-Replayed" not in terceira.headers
    # origem sem header_idempotencia ignora X-Delivery-Id
    for _ in range(2):
        r = cliente.post("/eventos/sistema-legado", json={"event": "x"}, headers={"X-Delivery-Id": "d-1"})
        assert "Idempotency-Replayed" not in r.headers


def test_retry_recupera_falha_transitoria(cliente, externos):
    externos["chat"].side_effect = [httpx.Response(503), httpx.Response(502), httpx.Response(200, json={})]
    entrega = enviar(cliente, evento_run()).json()["entregas"][0]
    assert (entrega["status"], entrega["tentativas"]) == ("entregue", 3)


def test_dlq_e_reprocessamento(cliente, externos):
    externos["chat"].respond(500)
    entrega = enviar(cliente, evento_run()).json()["entregas"][0]
    assert entrega["status"] == "dlq" and entrega["tentativas"] == 3 and entrega["erro"] == "http_500"

    itens = cliente.get("/dlq").json()["itens"]
    assert [i["id"] for i in itens] == [entrega["dlq_id"]]
    assert itens[0]["payload"] == {"text": "Robô Coletor Diário terminou com status success (42 itens)"}
    assert itens[0]["status"] == "pendente"

    # ainda fora do ar: continua pendente, com tentativas acumuladas
    r = cliente.post(f"/dlq/{entrega['dlq_id']}/retry")
    assert r.status_code == 502 and r.json()["erro"] == "reentrega_falhou"

    # 6 falhas seguidas abriram o breaker do destino; o operador confirma a volta e o fecha
    status = {c["nome"]: c["estado"] for c in cliente.get("/status/conectores").json()["conectores"]}
    assert status["webhook:chat-notificacoes"] == "open"
    externos["chat"].respond(200, json={})
    cliente.post("/status/conectores/webhook:chat-notificacoes/reset")
    r = cliente.post(f"/dlq/{entrega['dlq_id']}/retry")
    assert r.status_code == 200
    assert r.json()["status"] == "reprocessado" and r.json()["tentativas"] == 7
    assert corpo_enviado(externos["chat"]) == itens[0]["payload"]

    assert cliente.post(f"/dlq/{entrega['dlq_id']}/retry").status_code == 409
    assert cliente.post("/dlq/nao-existe/retry").status_code == 404
    assert cliente.get("/dlq?status=pendente").json()["itens"] == []
    assert len(cliente.get("/dlq?status=reprocessado").json()["itens"]) == 1


def test_erro_4xx_vai_direto_para_dlq(cliente, externos):
    externos["chat"].respond(400)
    entrega = enviar(cliente, evento_run()).json()["entregas"][0]
    assert (entrega["status"], entrega["tentativas"], entrega["erro"]) == ("dlq", 1, "http_400")


def test_erro_de_mapeamento_nao_derruba_outras_rotas(cliente, externos):
    corpo = json.loads(evento_run())
    corpo["run"]["finished_at"] = "ontem"
    entregas = enviar(cliente, json.dumps(corpo).encode()).json()["entregas"]
    assert [e["status"] for e in entregas] == ["entregue", "erro_mapeamento"]
    assert "data inválida" in entregas[1]["erro"]


async def test_mesma_chave_em_paralelo_entrega_uma_vez(cfg, externos, monkeypatch):
    """Duas requisições simultâneas com a mesma chave: uma processa, a outra recebe 409."""
    import asyncio as aio

    import httpx as hx

    from hub.conectores import Conectores
    from hub.eventos import Eventos
    from hub.metricas import Metricas
    from hub.rotas import carregar_rotas
    from hub.store import StoreMemoria

    monkeypatch.setenv("PAINEL_WEBHOOK_SECRET", "segredo-de-teste")
    monkeypatch.setenv("NOTIFY_WEBHOOK_URL", "http://hooks.test/chat")
    monkeypatch.setenv("AUDITORIA_WEBHOOK_URL", "http://hooks.test/auditoria")

    async def lento(request):
        await aio.sleep(0.1)
        return hx.Response(200, json={})

    externos["chat"].side_effect = lento
    metricas = Metricas()
    async with hx.AsyncClient() as http:
        conectores = Conectores(cfg, http, metricas, lambda *a: None)
        servico = Eventos(carregar_rotas(cfg.routes_file), conectores, StoreMemoria(), metricas, 3600)
        corpo = evento_run()
        headers = {"x-signature": assinar(corpo), "idempotency-key": "paralela"}

        async def enviar():
            try:
                return (await servico.receber("painel-robos", corpo, headers)).status
            except Exception as exc:  # ErroHTTP
                return exc.status

        status = await aio.gather(*(enviar() for _ in range(5)))
    assert sorted(status) == [200, 409, 409, 409, 409]
    assert externos["chat"].call_count == 1
