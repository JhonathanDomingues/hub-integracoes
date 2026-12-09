package resiliencia

import (
	"math"
	"sync"
	"time"
)

// Estados do circuit breaker (nomes do contrato).
const (
	Fechado    = "closed"
	Aberto     = "open"
	MeioAberto = "half-open"
)

// Breaker é um circuit breaker por conector, seguro para uso concorrente.
type Breaker struct {
	Nome         string
	LimiteFalhas int
	Cooldown     time.Duration

	agora   func() time.Time
	aoMudar func(nome, de, para string, falhas int)

	mu        sync.Mutex
	estado    string
	falhas    int
	abertoAte time.Time
	sonda     bool
}

// NovoBreaker cria um breaker fechado. aoMudar (opcional) é chamado fora do lock.
func NovoBreaker(nome string, limite int, cooldown time.Duration, aoMudar func(nome, de, para string, falhas int)) *Breaker {
	return &Breaker{Nome: nome, LimiteFalhas: limite, Cooldown: cooldown, agora: time.Now, aoMudar: aoMudar, estado: Fechado}
}

// ComRelogio troca o relógio (testes).
func (b *Breaker) ComRelogio(agora func() time.Time) *Breaker {
	b.agora = agora
	return b
}

type transicao struct {
	de, para string
	falhas   int
}

func (b *Breaker) notificar(t *transicao) {
	if t != nil && b.aoMudar != nil {
		b.aoMudar(b.Nome, t.de, t.para, t.falhas)
	}
}

func (b *Breaker) mudar(novo string) *transicao {
	if b.estado == novo {
		return nil
	}
	t := &transicao{de: b.estado, para: novo, falhas: b.falhas}
	b.estado = novo
	return t
}

// Permitir devolve *Falha "circuito_aberto" se a chamada não deve sair.
func (b *Breaker) Permitir() error {
	b.mu.Lock()
	var t *transicao
	defer func() { b.mu.Unlock(); b.notificar(t) }()

	switch b.estado {
	case Fechado:
		return nil
	case Aberto:
		agora := b.agora()
		if agora.Before(b.abertoAte) {
			return &Falha{Motivo: "circuito_aberto", Restante: b.abertoAte.Sub(agora)}
		}
		t = b.mudar(MeioAberto)
	}
	if b.sonda { // meio-aberto: uma sonda por vez
		return &Falha{Motivo: "circuito_aberto"}
	}
	b.sonda = true
	return nil
}

// Sucesso registra uma chamada bem-sucedida.
func (b *Breaker) Sucesso() {
	b.mu.Lock()
	b.sonda = false
	b.falhas = 0
	t := b.mudar(Fechado)
	b.mu.Unlock()
	b.notificar(t)
}

// Falha registra uma falha transitória.
func (b *Breaker) Falha() {
	b.mu.Lock()
	b.sonda = false
	b.falhas++
	var t *transicao
	if b.estado == MeioAberto || b.falhas >= b.LimiteFalhas {
		b.abertoAte = b.agora().Add(b.Cooldown)
		t = b.mudar(Aberto)
	}
	b.mu.Unlock()
	b.notificar(t)
}

// Liberar devolve a vaga da sonda quando a chamada foi cancelada sem veredito.
func (b *Breaker) Liberar() {
	b.mu.Lock()
	b.sonda = false
	b.mu.Unlock()
}

// Reset fecha o breaker manualmente.
func (b *Breaker) Reset() {
	b.mu.Lock()
	b.sonda = false
	b.falhas = 0
	t := b.mudar(Fechado)
	b.mu.Unlock()
	b.notificar(t)
}

// Snapshot é a visão do breaker exposta em /status/conectores.
type Snapshot struct {
	Nome               string  `json:"nome"`
	Estado             string  `json:"estado"`
	FalhasConsecutivas int     `json:"falhas_consecutivas"`
	LimiteFalhas       int     `json:"limite_falhas"`
	CooldownMS         int64   `json:"cooldown_ms"`
	AbertoAte          *string `json:"aberto_ate"`
}

func (b *Breaker) estadoAtual() string {
	if b.estado == Aberto && !b.agora().Before(b.abertoAte) {
		return MeioAberto // pronto para a próxima sonda
	}
	return b.estado
}

// Estado devolve o estado efetivo.
func (b *Breaker) Estado() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.estadoAtual()
}

// Snapshot devolve o estado para a API.
func (b *Breaker) Snapshot() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := Snapshot{
		Nome:               b.Nome,
		Estado:             b.estadoAtual(),
		FalhasConsecutivas: b.falhas,
		LimiteFalhas:       b.LimiteFalhas,
		CooldownMS:         b.Cooldown.Milliseconds(),
	}
	if s.Estado == Aberto {
		ate := b.abertoAte.UTC().Format("2006-01-02T15:04:05.000Z")
		s.AbertoAte = &ate
	}
	return s
}

// ValorMetrica: 0=closed, 1=half-open, 2=open.
func (b *Breaker) ValorMetrica() float64 {
	switch b.Estado() {
	case Aberto:
		return 2
	case MeioAberto:
		return 1
	}
	return 0
}

// SegundosRetryAfter arredonda o tempo restante para cima (mínimo 1).
func SegundosRetryAfter(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}
