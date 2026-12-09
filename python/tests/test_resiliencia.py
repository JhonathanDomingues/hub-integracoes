import pytest

from hub.resiliencia import CacheTTL, CircuitBreaker, CircuitoAberto, FalhaConector, com_retry


class Relogio:
    def __init__(self):
        self.agora = 1000.0

    def __call__(self):
        return self.agora


# --------------------------------------------------------------------------- retry


async def test_retry_repete_falha_transitoria_com_backoff_exponencial():
    esperas: list[float] = []
    chamadas = 0

    async def dormir(s):
        esperas.append(s)

    async def operacao():
        nonlocal chamadas
        chamadas += 1
        if chamadas < 3:
            raise FalhaConector("http_503", transitoria=True, status=503)
        return "ok"

    resultado, tentativas = await com_retry(
        operacao, tentativas=3, base_s=0.1, max_s=2, dormir=dormir, aleatorio=lambda: 1.0
    )
    assert (resultado, tentativas) == ("ok", 3)
    assert esperas == pytest.approx([0.1, 0.2])  # base * 2^i (jitter máximo)


async def test_retry_full_jitter_e_teto():
    esperas: list[float] = []

    async def dormir(s):
        esperas.append(s)

    async def sempre_falha():
        raise FalhaConector("timeout", transitoria=True)

    with pytest.raises(FalhaConector) as erro:
        await com_retry(sempre_falha, tentativas=5, base_s=1, max_s=3, dormir=dormir, aleatorio=lambda: 0.5)
    assert erro.value.tentativas == 5
    assert esperas == pytest.approx([0.5, 1.0, 1.5, 1.5])  # 0.5 * min(3, 1, 2, 4, 8)


async def test_retry_nao_repete_erro_permanente():
    chamadas = 0

    async def operacao():
        nonlocal chamadas
        chamadas += 1
        raise FalhaConector.de_status(400)

    with pytest.raises(FalhaConector) as erro:
        await com_retry(operacao, tentativas=3, base_s=0, max_s=0)
    assert chamadas == 1 and erro.value.tentativas == 1 and erro.value.motivo == "http_400"


@pytest.mark.parametrize("status, transitoria", [(429, True), (500, True), (503, True), (400, False), (404, False), (422, False)])
def test_classificacao_por_status(status, transitoria):
    assert FalhaConector.de_status(status).transitoria is transitoria


# --------------------------------------------------------------------------- breaker


def test_breaker_abre_apos_limite_e_rejeita_rapido():
    relogio = Relogio()
    transicoes = []
    cb = CircuitBreaker("x", 3, 10, relogio=relogio, ao_mudar=lambda *a: transicoes.append(a[1:3]))
    for _ in range(3):
        cb.permitir()
        cb.falha()
    assert cb.estado == "open"
    with pytest.raises(CircuitoAberto) as erro:
        cb.permitir()
    assert erro.value.segundos_restantes == pytest.approx(10)
    assert transicoes == [("closed", "open")]
    assert cb.snapshot()["aberto_ate"] is not None


def test_breaker_sucesso_zera_contagem():
    cb = CircuitBreaker("x", 3, 10, relogio=Relogio())
    for _ in range(2):
        cb.permitir()
        cb.falha()
    cb.permitir()
    cb.sucesso()
    cb.permitir()
    cb.falha()
    assert cb.estado == "closed"
    assert cb.snapshot()["falhas_consecutivas"] == 1


def test_breaker_half_open_permite_uma_sonda_e_fecha_com_sucesso():
    relogio = Relogio()
    cb = CircuitBreaker("x", 1, 5, relogio=relogio)
    cb.permitir()
    cb.falha()
    relogio.agora += 5
    assert cb.estado == "half-open"
    cb.permitir()  # sonda
    with pytest.raises(CircuitoAberto):
        cb.permitir()  # segunda chamada concorrente é barrada
    cb.sucesso()
    assert cb.estado == "closed"
    cb.permitir()


def test_breaker_half_open_reabre_com_falha():
    relogio = Relogio()
    cb = CircuitBreaker("x", 2, 5, relogio=relogio)
    for _ in range(2):
        cb.permitir()
        cb.falha()
    relogio.agora += 6
    cb.permitir()
    cb.falha()
    assert cb.estado == "open"
    assert cb.segundos_restantes() == pytest.approx(5)


def test_breaker_sonda_cancelada_e_liberada():
    relogio = Relogio()
    cb = CircuitBreaker("x", 1, 1, relogio=relogio)
    cb.permitir()
    cb.falha()
    relogio.agora += 1
    cb.permitir()
    cb.liberar()  # a chamada perdeu a corrida e foi cancelada
    cb.permitir()  # outra sonda pode sair


def test_breaker_reset_manual():
    cb = CircuitBreaker("x", 1, 60, relogio=Relogio())
    cb.permitir()
    cb.falha()
    cb.reset()
    assert cb.estado == "closed"
    cb.permitir()


# --------------------------------------------------------------------------- cache


def test_cache_expira_e_respeita_limite():
    relogio = Relogio()
    cache = CacheTTL(10, 2, relogio=relogio)
    cache.guardar("a", 1)
    cache.guardar("b", 2)
    cache.guardar("c", 3)  # descarta "a", o mais antigo
    assert cache.obter("a") is None
    assert cache.obter("b") == 2
    relogio.agora += 10
    assert cache.obter("c") is None


def test_cache_desligado_com_ttl_zero():
    cache = CacheTTL(0, 10)
    cache.guardar("a", 1)
    assert cache.obter("a") is None
