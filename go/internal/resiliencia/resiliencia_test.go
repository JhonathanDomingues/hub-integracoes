package resiliencia

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type relogio struct {
	mu    sync.Mutex
	agora time.Time
}

func (r *relogio) Agora() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.agora }
func (r *relogio) Avancar(d time.Duration) {
	r.mu.Lock()
	r.agora = r.agora.Add(d)
	r.mu.Unlock()
}

func novoRelogio() *relogio { return &relogio{agora: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)} }

// ------------------------------------------------------------------ retry

func politica(tentativas int, base, max time.Duration, esperas *[]time.Duration) PoliticaRetry {
	return PoliticaRetry{
		Tentativas: tentativas, Base: base, Max: max,
		Aleatorio: func() float64 { return 1 },
		Dormir: func(_ context.Context, d time.Duration) error {
			*esperas = append(*esperas, d)
			return nil
		},
	}
}

func TestRetryRepeteTransitorioComBackoffExponencial(t *testing.T) {
	var esperas []time.Duration
	chamadas := 0
	n, err := politica(3, 100*time.Millisecond, 2*time.Second, &esperas).Executar(context.Background(), func(context.Context) error {
		chamadas++
		if chamadas < 3 {
			return FalhaDeStatus(503)
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(esperas) != 2 || esperas[0] != 100*time.Millisecond || esperas[1] != 200*time.Millisecond {
		t.Fatalf("esperas = %v", esperas)
	}
}

func TestRetryRespeitaTetoEPreencheTentativas(t *testing.T) {
	var esperas []time.Duration
	p := politica(5, time.Second, 3*time.Second, &esperas)
	p.Aleatorio = func() float64 { return 0.5 }
	_, err := p.Executar(context.Background(), func(context.Context) error {
		return &Falha{Motivo: "timeout", Transitoria: true}
	})
	f := ComoFalha(err)
	if f == nil || f.Tentativas != 5 {
		t.Fatalf("err = %#v", err)
	}
	quer := []time.Duration{500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 1500 * time.Millisecond}
	for i := range quer {
		if esperas[i] != quer[i] {
			t.Fatalf("esperas = %v; quer %v", esperas, quer)
		}
	}
}

func TestRetryNaoRepetePermanenteNemCancelamento(t *testing.T) {
	var esperas []time.Duration
	chamadas := 0
	_, err := politica(3, 0, 0, &esperas).Executar(context.Background(), func(context.Context) error {
		chamadas++
		return FalhaDeStatus(400)
	})
	if chamadas != 1 || ComoFalha(err).Motivo != "http_400" {
		t.Fatalf("chamadas=%d err=%v", chamadas, err)
	}
	chamadas = 0
	_, err = politica(3, 0, 0, &esperas).Executar(context.Background(), func(context.Context) error {
		chamadas++
		return context.Canceled
	})
	if chamadas != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("chamadas=%d err=%v", chamadas, err)
	}
}

func TestClassificacaoPorStatus(t *testing.T) {
	for status, transitoria := range map[int]bool{429: true, 500: true, 503: true, 400: false, 404: false, 422: false} {
		if FalhaDeStatus(status).Transitoria != transitoria {
			t.Errorf("status %d", status)
		}
	}
}

// ------------------------------------------------------------------ breaker

func TestBreakerAbreAposLimite(t *testing.T) {
	r := novoRelogio()
	var transicoes []string
	b := NovoBreaker("x", 3, 10*time.Second, func(_, de, para string, _ int) { transicoes = append(transicoes, de+">"+para) }).ComRelogio(r.Agora)
	for i := 0; i < 3; i++ {
		if err := b.Permitir(); err != nil {
			t.Fatal(err)
		}
		b.Falha()
	}
	err := b.Permitir()
	f := ComoFalha(err)
	if f == nil || f.Motivo != "circuito_aberto" || f.Restante != 10*time.Second {
		t.Fatalf("err = %#v", err)
	}
	if b.Estado() != Aberto || len(transicoes) != 1 || transicoes[0] != "closed>open" {
		t.Fatalf("estado=%s transicoes=%v", b.Estado(), transicoes)
	}
	if b.Snapshot().AbertoAte == nil || b.ValorMetrica() != 2 {
		t.Fatal("snapshot/métrica do estado aberto")
	}
	if SegundosRetryAfter(1500*time.Millisecond) != 2 || SegundosRetryAfter(0) != 1 {
		t.Fatal("Retry-After")
	}
}

func TestBreakerSucessoZeraContagem(t *testing.T) {
	b := NovoBreaker("x", 3, time.Second, nil)
	for i := 0; i < 2; i++ {
		_ = b.Permitir()
		b.Falha()
	}
	_ = b.Permitir()
	b.Sucesso()
	_ = b.Permitir()
	b.Falha()
	if b.Estado() != Fechado || b.Snapshot().FalhasConsecutivas != 1 {
		t.Fatalf("estado=%s", b.Estado())
	}
}

func TestBreakerHalfOpenUmaSondaPorVez(t *testing.T) {
	r := novoRelogio()
	b := NovoBreaker("x", 1, 5*time.Second, nil).ComRelogio(r.Agora)
	_ = b.Permitir()
	b.Falha()
	r.Avancar(5 * time.Second)
	if b.Estado() != MeioAberto {
		t.Fatalf("estado = %s", b.Estado())
	}
	if err := b.Permitir(); err != nil {
		t.Fatal("a sonda deveria passar")
	}
	if err := b.Permitir(); err == nil {
		t.Fatal("segunda chamada concorrente deveria ser barrada")
	}
	b.Sucesso()
	if b.Estado() != Fechado || b.Permitir() != nil {
		t.Fatal("deveria fechar")
	}
}

func TestBreakerHalfOpenReabreESondaCanceladaLibera(t *testing.T) {
	r := novoRelogio()
	b := NovoBreaker("x", 2, 5*time.Second, nil).ComRelogio(r.Agora)
	for i := 0; i < 2; i++ {
		_ = b.Permitir()
		b.Falha()
	}
	r.Avancar(6 * time.Second)
	_ = b.Permitir()
	b.Falha()
	if b.Estado() != Aberto {
		t.Fatalf("estado = %s", b.Estado())
	}
	r.Avancar(5 * time.Second)
	_ = b.Permitir()
	b.Liberar() // perdeu a corrida e foi cancelada
	if err := b.Permitir(); err != nil {
		t.Fatal("outra sonda deveria poder sair")
	}
	b.Reset()
	if b.Estado() != Fechado {
		t.Fatal("reset deveria fechar")
	}
}

func TestBreakerConcorrente(t *testing.T) {
	b := NovoBreaker("x", 50, time.Minute, nil)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if b.Permitir() == nil {
				if i%2 == 0 {
					b.Falha()
				} else {
					b.Sucesso()
				}
			}
			_ = b.Snapshot()
		}(i)
	}
	wg.Wait()
}

// ------------------------------------------------------------------ cache

func TestCacheExpiraERespeitaLimite(t *testing.T) {
	r := novoRelogio()
	c := NovoCache(10*time.Second, 2).ComRelogio(r.Agora)
	c.Guardar("a", 1)
	c.Guardar("b", 2)
	c.Guardar("c", 3)
	if _, ok := c.Obter("a"); ok {
		t.Fatal("'a' deveria ter sido descartado")
	}
	if v, ok := c.Obter("b"); !ok || v.(int) != 2 {
		t.Fatal("'b' deveria estar no cache")
	}
	r.Avancar(10 * time.Second)
	if _, ok := c.Obter("c"); ok {
		t.Fatal("'c' deveria ter expirado")
	}
	desligado := NovoCache(0, 10)
	desligado.Guardar("a", 1)
	if _, ok := desligado.Obter("a"); ok {
		t.Fatal("TTL 0 desliga o cache")
	}
}
