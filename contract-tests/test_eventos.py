"""Contrato de POST /eventos/{origem}, idempotência e DLQ."""

import json
import uuid

from conftest import assinar, enviar_evento, evento_run, status_conectores


def mensagens_chat(mock, robo: str) -> list[dict]:
    return [w for w in mock.webhooks("chat") if robo in w["corpo"].get("text", "")]


def test_evento_do_painel_de_robos(hub, mock):
    robo, corpo = evento_run()
    r = enviar_evento(hub, corpo)
    assert r.status_code == 200, r.text
    resultado = r.json()
    assert set(resultado) == {"evento_id", "origem", "evento", "entregas"}
    assert uuid.UUID(resultado["evento_id"])
    assert (resultado["origem"], resultado["evento"]) == ("painel-robos", "run.finished")
    assert resultado["entregas"] == [
        {"rota": "robos-fim-execucao-chat", "destino": "chat-notificacoes", "status": "entregue", "tentativas": 1, "dlq_id": None, "erro": None},
        {"rota": "robos-fim-execucao-auditoria", "destino": "auditoria", "status": "entregue", "tentativas": 1, "dlq_id": None, "erro": None},
    ]

    [chat] = mensagens_chat(mock, robo)
    assert chat["corpo"] == {"text": f"Robô {robo} terminou com status success (42 itens)"}
    assert chat["headers"]["idempotency-key"] == f"{resultado['evento_id']}:robos-fim-execucao-chat:chat-notificacoes"
    assert chat["headers"]["x-hub-evento-id"] == resultado["evento_id"]

    run_id = json.loads(corpo)["run"]["id"]
    delivery_id = json.loads(corpo)["delivery_id"]
    [auditoria] = [w for w in mock.webhooks("auditoria") if w["corpo"].get("execucao", {}).get("id") == run_id]
    assert auditoria["corpo"] == {
        "tipo": "execucao_robo",
        "execucao": {
            "id": run_id,
            "entrega_id": delivery_id,
            "robo": robo.upper(),
            "status": "success",
            "itens": 42,
            "duracao_ms": 330000,
            "inicio": "09/12/2026 11:00:00",
            "fim": "09/12/2026 11:05:30",
            "erro": None,
        },
    }


def test_filtro_por_status(hub, mock):
    robo, corpo = evento_run(status="failed", itens=0, erro="timeout no portal")
    rotas = [e["rota"] for e in enviar_evento(hub, corpo).json()["entregas"]]
    assert rotas == ["robos-fim-execucao-chat", "robos-fim-execucao-auditoria", "robos-falha-alerta"]
    textos = [w["corpo"]["text"] for w in mensagens_chat(mock, robo)]
    assert f"ALERTA: {robo} falhou: timeout no portal" in textos
    assert f"Robô {robo} terminou com status failed (0 itens)" in textos


def test_assinatura_obrigatoria(hub, mock):
    robo, corpo = evento_run()
    r = hub.post("/eventos/painel-robos", content=corpo, headers={"Content-Type": "application/json"})
    assert r.status_code == 401 and r.json()["erro"] == "assinatura_ausente"
    r = enviar_evento(hub, corpo, assinatura=assinar(corpo, "segredo-errado"))
    assert r.status_code == 401 and r.json()["erro"] == "assinatura_invalida"
    r = enviar_evento(hub, corpo + b" ", assinatura=assinar(corpo))  # corpo adulterado
    assert r.status_code == 401
    assert mensagens_chat(mock, robo) == []
    assert enviar_evento(hub, corpo, assinatura="sha256=" + assinar(corpo)).status_code == 200


def test_entrada_invalida(hub, mock):
    r = hub.post("/eventos/nao-existe", json={"event": "x"})
    assert r.status_code == 404 and r.json()["erro"] == "origem_desconhecida"
    for corpo in (b"{json quebrado", b"[1,2]", b'{"run":{}}', b'{"event":42}', b'{"event":"x"} lixo'):
        r = enviar_evento(hub, corpo)
        assert r.status_code == 400 and r.json()["erro"] == "evento_invalido", corpo
    grande = b'{"event":"run.finished","x":"' + b"a" * (300 * 1024) + b'"}'
    r = enviar_evento(hub, grande)
    assert r.status_code == 413 and r.json()["erro"] == "corpo_muito_grande"


def test_evento_sem_rota(hub, mock):
    corpo = json.dumps({"event": "run.started", "run": {"id": "x"}}).encode()
    r = enviar_evento(hub, corpo)
    assert r.status_code == 200 and r.json()["entregas"] == []


def test_origem_sem_assinatura(hub, mock):
    numero = uuid.uuid4().hex[:8]
    r = hub.post("/eventos/sistema-legado", json={"event": "pedido.criado", "pedido": {"numero": numero}, "cliente": {"nome": "maria"}})
    assert r.json()["entregas"][0]["status"] == "entregue"
    recebidos = [w["corpo"] for w in mock.webhooks("auditoria") if w["corpo"].get("pedido", {}).get("id") == numero]
    assert recebidos == [{"tipo": "pedido", "pedido": {"id": numero, "cliente": "MARIA"}}]


def test_idempotencia(hub, mock):
    robo, corpo = evento_run()
    chave = f"contrato-{uuid.uuid4()}"
    primeira = enviar_evento(hub, corpo, chave=chave)
    segunda = enviar_evento(hub, corpo, chave=chave)
    assert primeira.status_code == segunda.status_code == 200
    assert segunda.json() == primeira.json()
    assert segunda.headers.get("idempotency-replayed") == "true"
    assert "idempotency-replayed" not in primeira.headers
    assert len(mensagens_chat(mock, robo)) == 1  # não reentregou

    _, outro_corpo = evento_run(robo=robo, itens=7)
    r = enviar_evento(hub, outro_corpo, chave=chave)
    assert r.status_code == 422 and r.json()["erro"] == "idempotency_key_reutilizada"

    # a chave é por origem
    r = hub.post("/eventos/sistema-legado", json={"event": "outro"}, headers={"Idempotency-Key": chave})
    assert r.status_code == 200 and r.json()["evento_id"] != primeira.json()["evento_id"]


def test_x_delivery_id_do_painel_e_chave_de_idempotencia(hub, mock):
    """O painel-robos não manda Idempotency-Key; reenvia com o mesmo X-Delivery-Id."""
    robo, corpo = evento_run()
    entrega = json.loads(corpo)["delivery_id"]
    headers = {"Content-Type": "application/json", "X-Signature": assinar(corpo), "X-Delivery-Id": entrega}
    primeira = hub.post("/eventos/painel-robos", content=corpo, headers=headers)
    segunda = hub.post("/eventos/painel-robos", content=corpo, headers=headers)
    assert primeira.status_code == segunda.status_code == 200
    assert segunda.json() == primeira.json()
    assert segunda.headers.get("idempotency-replayed") == "true"
    assert len(mensagens_chat(mock, robo)) == 1


def test_retry_na_entrega(hub, mock):
    mock.modo("webhook", "503", vezes=2)
    robo, corpo = evento_run()
    entregas = enviar_evento(hub, corpo).json()["entregas"]
    # as duas entregas são paralelas e dividem as 2 falhas do mock: 2 entregas + 2 retries
    assert sum(e["tentativas"] for e in entregas) == 4
    assert all(e["status"] == "entregue" for e in entregas)
    assert len(mensagens_chat(mock, robo)) == 1


def test_dlq_e_reprocessamento(hub, mock):
    mock.modo("webhook", "500")
    robo, corpo = evento_run()
    entregas = enviar_evento(hub, corpo).json()["entregas"]
    assert [e["status"] for e in entregas] == ["dlq", "dlq"]
    chat = entregas[0]
    assert chat["tentativas"] == 3 and chat["erro"] == "http_500" and chat["dlq_id"]

    itens = {i["id"]: i for i in hub.get("/dlq", params={"status": "pendente"}).json()["itens"]}
    item = itens[chat["dlq_id"]]
    assert item["status"] == "pendente"
    assert item["payload"] == {"text": f"Robô {robo} terminou com status success (42 itens)"}
    assert (item["origem"], item["evento"], item["rota"], item["destino"]) == (
        "painel-robos", "run.finished", "robos-fim-execucao-chat", "chat-notificacoes",
    )
    assert item["ultimo_erro"] == "http_500"

    # ainda fora: continua pendente
    r = hub.post(f"/dlq/{chat['dlq_id']}/retry")
    assert r.status_code == 502 and r.json()["erro"] == "reentrega_falhou"

    mock.reset()
    hub.post("/status/conectores/webhook:chat-notificacoes/reset")
    r = hub.post(f"/dlq/{chat['dlq_id']}/retry")
    assert r.status_code == 200, r.text
    assert r.json()["status"] == "reprocessado"
    assert r.json()["tentativas"] > 3
    assert r.json()["ultimo_erro"] is None
    assert [w["corpo"] for w in mensagens_chat(mock, robo)] == [item["payload"]]

    r = hub.post(f"/dlq/{chat['dlq_id']}/retry")
    assert r.status_code == 409 and r.json()["erro"] == "dlq_item_ja_reprocessado"
    assert chat["dlq_id"] not in {i["id"] for i in hub.get("/dlq?status=pendente").json()["itens"]}
    assert chat["dlq_id"] in {i["id"] for i in hub.get("/dlq").json()["itens"]}


def test_dlq_erros(hub, mock):
    r = hub.post("/dlq/nao-existe/retry")
    assert r.status_code == 404 and r.json()["erro"] == "dlq_item_nao_encontrado"
    r = hub.get("/dlq?status=qualquer")
    assert r.status_code == 400 and r.json()["erro"] == "status_invalido"


def test_breaker_do_destino_manda_direto_para_dlq(hub, mock):
    mock.modo("webhook", "500")
    for _ in range(3):
        enviar_evento(hub, evento_run()[1])
    assert status_conectores(hub)["webhook:chat-notificacoes"]["estado"] == "open"
    entrega = enviar_evento(hub, evento_run()[1]).json()["entregas"][0]
    assert entrega["status"] == "dlq" and entrega["erro"] == "circuito_aberto"


def test_erro_4xx_do_destino_nao_tem_retry(hub, mock):
    mock.modo("webhook", "400")
    entrega = enviar_evento(hub, evento_run()[1]).json()["entregas"][0]
    assert (entrega["status"], entrega["tentativas"], entrega["erro"]) == ("dlq", 1, "http_400")
