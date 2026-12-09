"""Contrato de /health, /metrics, X-Request-ID e erros genéricos."""

from conftest import CNPJ_COMPLETO


def test_health(hub):
    corpo = hub.get("/health").json()
    assert corpo["status"] == "ok"
    assert corpo["implementacao"] in ("python", "go")
    assert corpo["store"] in ("memory", "postgres")


def test_request_id(hub):
    r = hub.get("/health", headers={"X-Request-ID": "contrato-123"})
    assert r.headers["x-request-id"] == "contrato-123"
    gerado = hub.get("/health").headers["x-request-id"]
    assert len(gerado) == 32 and gerado.isalnum()
    assert hub.get("/health", headers={"X-Request-ID": "a b"}).headers["x-request-id"] != "a b"


def test_metrics(hub, mock):
    hub.get(f"/empresas/{CNPJ_COMPLETO}")
    r = hub.get("/metrics")
    assert r.status_code == 200
    assert r.headers["content-type"].startswith("text/plain")
    texto = r.text
    for linha in (
        "# TYPE hub_http_requests_total counter",
        "# TYPE hub_http_request_duration_seconds histogram",
        "# TYPE hub_conector_duracao_segundos histogram",
        "# TYPE hub_conector_erros_total counter",
        "# TYPE hub_cache_total counter",
        "# TYPE hub_entregas_total counter",
        "# TYPE hub_circuit_breaker_estado gauge",
    ):
        assert linha in texto
    assert 'hub_http_requests_total{metodo="GET",rota="/empresas/{cnpj}",status="200"}' in texto
    assert 'hub_conector_duracao_segundos_bucket{conector="brasilapi",le="0.005"}' in texto
    assert 'hub_conector_duracao_segundos_bucket{conector="brasilapi",le="+Inf"}' in texto
    assert 'hub_circuit_breaker_estado{conector="webhook:chat-notificacoes"}' in texto


def test_rota_inexistente(hub):
    r = hub.get("/nao-existe")
    assert r.status_code == 404
    assert r.json()["erro"] == "nao_encontrado"
    r = hub.delete("/health")
    assert r.status_code == 405 and r.json()["erro"] == "metodo_nao_permitido"


def test_contrato_publicado(hub):
    r = hub.get("/openapi.yaml")
    assert r.status_code == 200 and r.text.startswith("openapi: 3.1.0")
    assert hub.get("/openapi.json").json()["info"]["title"] == "Hub de Integrações"
    assert hub.get("/docs").status_code == 200
