// Pacote metricas expõe métricas no formato texto do Prometheus, sem dependências.
//
// Nomes, rótulos e buckets são idênticos aos da versão Python (fazem parte do
// contrato). Escrito à mão porque são poucas séries e, assim, as duas versões
// produzem o mesmo texto.
package metricas

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Buckets padrão de latência, em segundos.
var Buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Rotulo é um par nome=valor.
type Rotulo struct{ Nome, Valor string }

// R cria a lista de rótulos a partir de pares nome, valor.
func R(pares ...string) []Rotulo {
	out := make([]Rotulo, 0, len(pares)/2)
	for i := 0; i+1 < len(pares); i += 2 {
		out = append(out, Rotulo{pares[i], pares[i+1]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Nome < out[j].Nome })
	return out
}

func chave(r []Rotulo) string {
	var b strings.Builder
	for _, x := range r {
		b.WriteString(x.Nome)
		b.WriteByte(0)
		b.WriteString(x.Valor)
		b.WriteByte(0)
	}
	return b.String()
}

var escapador = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func formatar(r []Rotulo, extra ...Rotulo) string {
	todos := append(append([]Rotulo{}, r...), extra...)
	if len(todos) == 0 {
		return ""
	}
	partes := make([]string, len(todos))
	for i, x := range todos {
		partes[i] = fmt.Sprintf(`%s="%s"`, x.Nome, escapador.Replace(x.Valor))
	}
	return "{" + strings.Join(partes, ",") + "}"
}

func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// Contador é um counter com rótulos.
type Contador struct {
	nome, ajuda string
	mu          sync.Mutex
	series      map[string]*serieContador
}

type serieContador struct {
	rotulos []Rotulo
	valor   float64
}

// Inc soma 1 à série dos rótulos dados (pares nome, valor).
func (c *Contador) Inc(pares ...string) {
	r := R(pares...)
	k := chave(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.series[k]
	if !ok {
		s = &serieContador{rotulos: r}
		c.series[k] = s
	}
	s.valor++
}

func (c *Contador) expor(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n", c.nome, c.ajuda, c.nome)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range chavesOrdenadas(c.series) {
		s := c.series[k]
		fmt.Fprintf(b, "%s%s %s\n", c.nome, formatar(s.rotulos), num(s.valor))
	}
}

// Histograma é um histogram com rótulos.
type Histograma struct {
	nome, ajuda string
	buckets     []float64
	mu          sync.Mutex
	series      map[string]*serieHistograma
}

type serieHistograma struct {
	rotulos    []Rotulo
	contagens  []float64 // por bucket, não cumulativas
	soma, cont float64
}

// Observar registra um valor (em segundos) na série dos rótulos dados.
func (h *Histograma) Observar(valor float64, pares ...string) {
	r := R(pares...)
	k := chave(r)
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.series[k]
	if !ok {
		s = &serieHistograma{rotulos: r, contagens: make([]float64, len(h.buckets))}
		h.series[k] = s
	}
	for i, limite := range h.buckets {
		if valor <= limite {
			s.contagens[i]++
			break
		}
	}
	s.soma += valor
	s.cont++
}

func (h *Histograma) expor(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s histogram\n", h.nome, h.ajuda, h.nome)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, k := range chavesOrdenadas(h.series) {
		s := h.series[k]
		acumulado := 0.0
		for i, limite := range h.buckets {
			acumulado += s.contagens[i]
			le := strconv.FormatFloat(limite, 'g', -1, 64)
			fmt.Fprintf(b, "%s_bucket%s %s\n", h.nome, formatar(s.rotulos, Rotulo{"le", le}), num(acumulado))
		}
		fmt.Fprintf(b, "%s_bucket%s %s\n", h.nome, formatar(s.rotulos, Rotulo{"le", "+Inf"}), num(s.cont))
		fmt.Fprintf(b, "%s_sum%s %s\n", h.nome, formatar(s.rotulos), strconv.FormatFloat(s.soma, 'f', 6, 64))
		fmt.Fprintf(b, "%s_count%s %s\n", h.nome, formatar(s.rotulos), num(s.cont))
	}
}

// Gauge é calculado na hora da coleta.
type Gauge struct {
	Nome, Ajuda string
	Coletar     func() map[string]float64 // valor do rótulo único -> valor
	Rotulo      string
}

func (g Gauge) expor(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n", g.Nome, g.Ajuda, g.Nome)
	valores := g.Coletar()
	for _, k := range chavesOrdenadas(valores) {
		fmt.Fprintf(b, "%s%s %s\n", g.Nome, formatar([]Rotulo{{g.Rotulo, k}}), num(valores[k]))
	}
}

func chavesOrdenadas[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// Metricas reúne todas as séries do hub.
type Metricas struct {
	Requisicoes     *Contador
	DuracaoHTTP     *Histograma
	DuracaoConector *Histograma
	ErrosConector   *Contador
	Cache           *Contador
	Entregas        *Contador

	mu     sync.Mutex
	gauges []Gauge
}

func novoContador(nome, ajuda string) *Contador {
	return &Contador{nome: nome, ajuda: ajuda, series: map[string]*serieContador{}}
}

func novoHistograma(nome, ajuda string) *Histograma {
	return &Histograma{nome: nome, ajuda: ajuda, buckets: Buckets, series: map[string]*serieHistograma{}}
}

// Nova cria o registro com as métricas do contrato.
func Nova() *Metricas {
	return &Metricas{
		Requisicoes:     novoContador("hub_http_requests_total", "Requisições HTTP recebidas pelo hub."),
		DuracaoHTTP:     novoHistograma("hub_http_request_duration_seconds", "Latência das requisições HTTP recebidas pelo hub."),
		DuracaoConector: novoHistograma("hub_conector_duracao_segundos", "Latência de cada tentativa de chamada a um conector."),
		ErrosConector:   novoContador("hub_conector_erros_total", "Falhas em chamadas a conectores, por motivo."),
		Cache:           novoContador("hub_cache_total", "Consultas ao cache de leitura."),
		Entregas:        novoContador("hub_entregas_total", "Entregas de eventos por destino e status."),
	}
}

// RegistrarGauge adiciona um gauge calculado na coleta.
func (m *Metricas) RegistrarGauge(g Gauge) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauges = append(m.gauges, g)
}

// Expor gera o texto completo para /metrics.
func (m *Metricas) Expor() string {
	var b strings.Builder
	m.Requisicoes.expor(&b)
	m.DuracaoHTTP.expor(&b)
	m.DuracaoConector.expor(&b)
	m.ErrosConector.expor(&b)
	m.Cache.expor(&b)
	m.Entregas.expor(&b)
	m.mu.Lock()
	gauges := append([]Gauge{}, m.gauges...)
	m.mu.Unlock()
	for _, g := range gauges {
		g.expor(&b)
	}
	return b.String()
}
