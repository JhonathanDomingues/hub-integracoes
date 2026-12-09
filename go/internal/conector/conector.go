// Pacote conector implementa os conectores HTTP plugáveis (BrasilAPI, ViaCEP,
// Open-Meteo e webhook genérico).
//
// Todos passam pelo mesmo ConectorHTTP, que aplica, nesta ordem:
// cache (só GET) -> retry -> circuit breaker -> timeout -> métricas.
// Cada conector tem sua base_url (configurável) e seu próprio breaker.
package conector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"hub-integracoes/internal/config"
	"hub-integracoes/internal/logs"
	"hub-integracoes/internal/metricas"
	"hub-integracoes/internal/resiliencia"
)

// UserAgent enviado às APIs externas.
const UserAgent = "hub-integracoes/1.0 (+go)"

const limiteResposta = 5 << 20 // 5 MiB

// Resposta de um GET: 200 ou 404 (o resto vira *resiliencia.Falha).
type Resposta struct {
	Status int
	Corpo  []byte
}

// ConectorHTTP é um cliente HTTP com resiliência para um serviço externo.
type ConectorHTTP struct {
	Nome    string
	BaseURL string
	Timeout time.Duration
	Breaker *resiliencia.Breaker

	cliente  *http.Client
	retry    resiliencia.PoliticaRetry
	metricas *metricas.Metricas
	cache    *resiliencia.Cache
}

func (c *ConectorHTTP) tentativa(ctx context.Context, metodo, alvo string, corpo []byte, headers map[string]string) (*Resposta, error) {
	if err := c.Breaker.Permitir(); err != nil {
		return nil, err
	}
	ctxTentativa, cancelar := context.WithTimeout(ctx, c.Timeout)
	defer cancelar()

	inicio := time.Now()
	resp, err := c.fazer(ctxTentativa, metodo, alvo, corpo, headers)
	c.metricas.DuracaoConector.Observar(time.Since(inicio).Seconds(), "conector", c.Nome)

	if err != nil && ctx.Err() != nil { // cancelado por quem chamou (ex.: perdeu a corrida)
		c.Breaker.Liberar()
		return nil, ctx.Err()
	}
	var falha *resiliencia.Falha
	switch {
	case err != nil && (errors.Is(err, context.DeadlineExceeded) || ehTimeout(err)):
		falha = &resiliencia.Falha{Motivo: "timeout", Transitoria: true}
	case err != nil:
		falha = &resiliencia.Falha{Motivo: "conexao", Transitoria: true}
	case resp.Status >= 400 && !(metodo == http.MethodGet && resp.Status == http.StatusNotFound):
		falha = resiliencia.FalhaDeStatus(resp.Status)
	}
	if falha != nil {
		c.metricas.ErrosConector.Inc("conector", c.Nome, "motivo", falha.Motivo)
		if falha.Transitoria {
			c.Breaker.Falha()
		} else {
			c.Breaker.Sucesso() // 4xx: o serviço está de pé, o problema é o pedido
		}
		return nil, falha
	}
	c.Breaker.Sucesso()
	return resp, nil
}

func ehTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (c *ConectorHTTP) fazer(ctx context.Context, metodo, alvo string, corpo []byte, headers map[string]string) (*Resposta, error) {
	var leitor io.Reader
	if corpo != nil {
		leitor = bytes.NewReader(corpo)
	}
	req, err := http.NewRequestWithContext(ctx, metodo, alvo, leitor)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/json")
	if id := logs.RequestID(ctx); id != "" {
		req.Header.Set("X-Request-ID", id)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.cliente.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	dados, err := io.ReadAll(io.LimitReader(resp.Body, limiteResposta))
	if err != nil {
		return nil, err
	}
	return &Resposta{Status: resp.StatusCode, Corpo: dados}, nil
}

func (c *ConectorHTTP) executar(ctx context.Context, metodo, alvo string, corpo []byte, headers map[string]string) (*Resposta, int, error) {
	var resp *Resposta
	tentativas, err := c.retry.Executar(ctx, func(ctx context.Context) error {
		r, err := c.tentativa(ctx, metodo, alvo, corpo, headers)
		resp = r
		return err
	})
	if f := resiliencia.ComoFalha(err); f != nil && f.Motivo == "circuito_aberto" {
		c.metricas.ErrosConector.Inc("conector", c.Nome, "motivo", f.Motivo)
	}
	return resp, tentativas, err
}

func (c *ConectorHTTP) url(caminho string, params url.Values) string {
	u := c.BaseURL + caminho
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	return u
}

// GetJSON faz GET com cache. 200 e 404 são respostas; o resto vira *resiliencia.Falha.
func (c *ConectorHTTP) GetJSON(ctx context.Context, caminho string, params url.Values, lerCache bool) (*Resposta, error) {
	alvo := c.url(caminho, params)
	if c.cache != nil && lerCache {
		if v, ok := c.cache.Obter(alvo); ok {
			c.metricas.Cache.Inc("resultado", "hit")
			return v.(*Resposta), nil
		}
		c.metricas.Cache.Inc("resultado", "miss")
	}
	resp, _, err := c.executar(ctx, http.MethodGet, alvo, nil, nil)
	if err != nil {
		return nil, err
	}
	if !json.Valid(resp.Corpo) {
		return nil, &resiliencia.Falha{Motivo: "resposta_invalida"}
	}
	if c.cache != nil && resp.Status == http.StatusOK {
		c.cache.Guardar(alvo, resp)
	}
	return resp, nil
}

// EmCache devolve a resposta guardada, se houver.
func (c *ConectorHTTP) EmCache(caminho string, params url.Values) (*Resposta, bool) {
	if c.cache == nil {
		return nil, false
	}
	v, ok := c.cache.Obter(c.url(caminho, params))
	if !ok {
		return nil, false
	}
	return v.(*Resposta), true
}

// PostJSON envia o corpo para BaseURL (a URL completa do webhook) com retry.
// Devolve o número de tentativas usadas.
func (c *ConectorHTTP) PostJSON(ctx context.Context, corpo []byte, headers map[string]string) (int, error) {
	_, tentativas, err := c.executar(ctx, http.MethodPost, c.BaseURL, corpo, headers)
	return tentativas, err
}

// Conectores cria e guarda os conectores e seus breakers.
type Conectores struct {
	BrasilAPI *ConectorHTTP
	ViaCEP    *ConectorHTTP
	OpenMeteo *ConectorHTTP

	cfg      config.Config
	cliente  *http.Client
	metricas *metricas.Metricas
	cache    *resiliencia.Cache
	aoMudar  func(nome, de, para string, falhas int)

	mu    sync.RWMutex
	todos map[string]*ConectorHTTP
}

// NovosConectores cria os conectores de leitura. transporte nil usa um http.Transport próprio.
func NovosConectores(cfg config.Config, transporte http.RoundTripper, m *metricas.Metricas, aoMudar func(nome, de, para string, falhas int)) *Conectores {
	if transporte == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.MaxIdleConns = 512
		t.MaxIdleConnsPerHost = 128
		t.IdleConnTimeout = 90 * time.Second
		transporte = t
	}
	c := &Conectores{
		cfg:      cfg,
		cliente:  &http.Client{Transport: transporte, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		metricas: m,
		cache:    resiliencia.NovoCache(cfg.CacheTTL, cfg.CacheMaxItens),
		aoMudar:  aoMudar,
		todos:    map[string]*ConectorHTTP{},
	}
	c.BrasilAPI = c.criar("brasilapi", cfg.BrasilAPIURL, 0, true)
	c.ViaCEP = c.criar("viacep", cfg.ViaCEPURL, 0, true)
	c.OpenMeteo = c.criar("open-meteo", cfg.OpenMeteoURL, 0, true)
	return c
}

func (c *Conectores) criar(nome, baseURL string, timeout time.Duration, comCache bool) *ConectorHTTP {
	if timeout <= 0 {
		timeout = c.cfg.Timeout
	}
	con := &ConectorHTTP{
		Nome:     nome,
		BaseURL:  baseURL,
		Timeout:  timeout,
		Breaker:  resiliencia.NovoBreaker(nome, c.cfg.BreakerLimiteFalhas, c.cfg.BreakerCooldown, c.aoMudar),
		cliente:  c.cliente,
		retry:    resiliencia.PoliticaRetry{Tentativas: c.cfg.RetryTentativas, Base: c.cfg.RetryBase, Max: c.cfg.RetryMax},
		metricas: c.metricas,
	}
	if comCache {
		con.cache = c.cache
	}
	c.mu.Lock()
	c.todos[nome] = con
	c.mu.Unlock()
	return con
}

// RegistrarWebhook cria o conector de um destino de eventos ("webhook:<destino>").
func (c *Conectores) RegistrarWebhook(destino, url string, timeout time.Duration) *ConectorHTTP {
	return c.criar("webhook:"+destino, url, timeout, false)
}

// Webhook devolve o conector de um destino.
func (c *Conectores) Webhook(destino string) (*ConectorHTTP, bool) {
	return c.Obter("webhook:" + destino)
}

// Obter devolve um conector pelo nome.
func (c *Conectores) Obter(nome string) (*ConectorHTTP, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	con, ok := c.todos[nome]
	return con, ok
}

// Todos devolve os conectores em ordem alfabética.
func (c *Conectores) Todos() []*ConectorHTTP {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*ConectorHTTP, 0, len(c.todos))
	for _, con := range c.todos {
		out = append(out, con)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Nome < out[j].Nome })
	return out
}
