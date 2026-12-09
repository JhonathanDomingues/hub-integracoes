// Pacote api expõe o hub via net/http (ServeMux com padrões do Go 1.22+).
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"hub-integracoes/internal/conector"
	"hub-integracoes/internal/consultas"
	"hub-integracoes/internal/erros"
	"hub-integracoes/internal/eventos"
	"hub-integracoes/internal/logs"
	"hub-integracoes/internal/metricas"
	"hub-integracoes/internal/store"
)

// Servidor junta os serviços e expõe o http.Handler.
type Servidor struct {
	Consultas  *consultas.Consultas
	Eventos    *eventos.Servico
	Conectores *conector.Conectores
	Store      store.Store
	Metricas   *metricas.Metricas
	Log        *slog.Logger
	// ContractDir é usado para servir /openapi.yaml, /openapi.json e /docs.
	ContractDir string
}

// Handler monta as rotas com o middleware de observabilidade.
func (s *Servidor) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /empresas/{cnpj}", s.empresa)
	mux.HandleFunc("GET /cep/{cep}", s.cep)
	mux.HandleFunc("GET /feriados/{ano}", s.feriados)
	mux.HandleFunc("POST /eventos/{origem}", s.receberEvento)
	mux.HandleFunc("GET /dlq", s.listarDLQ)
	mux.HandleFunc("POST /dlq/{id}/retry", s.reprocessarDLQ)
	mux.HandleFunc("GET /status/conectores", s.statusConectores)
	mux.HandleFunc("POST /status/conectores/{nome}/reset", s.resetConector)
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /openapi.yaml", s.openapiYAML)
	mux.HandleFunc("GET /openapi.json", s.openapiJSON)
	mux.HandleFunc("GET /docs", s.docs)
	return s.observabilidade(mux)
}

// ------------------------------------------------------------------ middleware

var requestIDValido = regexp.MustCompile(`^[A-Za-z0-9._\-]{1,64}$`)

var errosDoMux = map[int]string{
	http.StatusNotFound:         `{"erro":"nao_encontrado","mensagem":"Rota não encontrada."}`,
	http.StatusMethodNotAllowed: `{"erro":"metodo_nao_permitido","mensagem":"Método não permitido."}`,
}

type gravador struct {
	http.ResponseWriter
	status      int
	reescrito   bool // 404/405 do próprio ServeMux convertidos para JSON
	cabecalhoOK bool
}

func (g *gravador) WriteHeader(status int) {
	if g.cabecalhoOK {
		return
	}
	g.cabecalhoOK = true
	g.status = status
	// O ServeMux responde 404/405 em texto puro; padroniza no formato de erro do contrato.
	// Os handlers do hub sempre escrevem JSON, então só o texto puro do mux é trocado.
	if corpo, ok := errosDoMux[status]; ok && strings.HasPrefix(g.Header().Get("Content-Type"), "text/plain") {
		g.reescrito = true
		g.Header().Set("Content-Type", "application/json")
		g.Header().Del("X-Content-Type-Options")
		g.ResponseWriter.WriteHeader(status)
		_, _ = io.WriteString(g.ResponseWriter, corpo)
		return
	}
	g.ResponseWriter.WriteHeader(status)
}

func (g *gravador) Write(b []byte) (int, error) {
	if !g.cabecalhoOK {
		g.WriteHeader(http.StatusOK)
	}
	if g.reescrito {
		return len(b), nil
	}
	return g.ResponseWriter.Write(b)
}

func (s *Servidor) observabilidade(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inicio := time.Now()
		id := r.Header.Get("X-Request-ID")
		if !requestIDValido.MatchString(id) {
			id = strings.ReplaceAll(eventos.NovoUUID(), "-", "")
		}
		w.Header().Set("X-Request-ID", id)
		r = r.WithContext(logs.ComRequestID(r.Context(), id))
		g := &gravador{ResponseWriter: w, status: http.StatusOK}

		defer func() {
			if p := recover(); p != nil {
				s.Log.ErrorContext(r.Context(), "erro não tratado", "panic", p)
				if !g.cabecalhoOK {
					escreverErro(g, erros.Novo(http.StatusInternalServerError, "erro_interno", "Erro interno."))
				}
			}
			duracao := time.Since(inicio)
			rota := rotaDoPadrao(r.Pattern)
			s.Metricas.Requisicoes.Inc("metodo", r.Method, "rota", rota, "status", strconv.Itoa(g.status))
			s.Metricas.DuracaoHTTP.Observar(duracao.Seconds(), "rota", rota)
			if rota != "/metrics" && rota != "/health" {
				s.Log.InfoContext(r.Context(), "requisicao",
					"metodo", r.Method, "rota", rota, "caminho", r.URL.Path, "status", g.status,
					"duracao_ms", float64(duracao.Microseconds())/1000)
			}
		}()
		next.ServeHTTP(g, r)
	})
}

// rotaDoPadrao transforma "GET /empresas/{cnpj}" em "/empresas/{cnpj}" (rótulo de métrica).
func rotaDoPadrao(padrao string) string {
	if i := strings.IndexByte(padrao, ' '); i >= 0 {
		padrao = padrao[i+1:]
	}
	if padrao == "" || padrao == "/" {
		return "desconhecida"
	}
	return padrao
}

// ------------------------------------------------------------------ respostas

func escreverJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(eventos.Serializar(v))
}

func escreverErro(w http.ResponseWriter, err error) {
	var e *erros.HTTP
	if !errors.As(err, &e) {
		e = erros.Novo(http.StatusInternalServerError, "erro_interno", "Erro interno.")
	}
	for k, v := range e.Headers {
		w.Header().Set(k, v)
	}
	escreverJSON(w, e.Status, e.Corpo())
}

func (s *Servidor) responder(w http.ResponseWriter, r *http.Request, v any, err error) {
	if err != nil {
		var e *erros.HTTP
		if !errors.As(err, &e) {
			s.Log.ErrorContext(r.Context(), "erro não tratado", "err", err.Error())
		}
		escreverErro(w, err)
		return
	}
	escreverJSON(w, http.StatusOK, v)
}

func lerCache(r *http.Request) bool {
	return !strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
}

// ------------------------------------------------------------------ consultas

func (s *Servidor) empresa(w http.ResponseWriter, r *http.Request) {
	v, err := s.Consultas.Empresa(r.Context(), r.PathValue("cnpj"), lerCache(r))
	s.responder(w, r, v, err)
}

func (s *Servidor) cep(w http.ResponseWriter, r *http.Request) {
	v, err := s.Consultas.CEP(r.Context(), r.PathValue("cep"), lerCache(r))
	s.responder(w, r, v, err)
}

func (s *Servidor) feriados(w http.ResponseWriter, r *http.Request) {
	v, err := s.Consultas.Feriados(r.Context(), r.PathValue("ano"), lerCache(r))
	s.responder(w, r, v, err)
}

// ------------------------------------------------------------------ eventos e DLQ

func (s *Servidor) receberEvento(w http.ResponseWriter, r *http.Request) {
	origem := r.PathValue("origem")
	if err := s.Eventos.OrigemExiste(origem); err != nil {
		escreverErro(w, err)
		return
	}
	corpo, err := io.ReadAll(io.LimitReader(r.Body, eventos.LimiteCorpo+1))
	if err != nil {
		escreverErro(w, erros.Novo(http.StatusBadRequest, "evento_invalido", "Não foi possível ler o corpo."))
		return
	}
	resp, err := s.Eventos.Receber(r.Context(), origem, corpo, r.Header)
	if err != nil {
		s.responder(w, r, nil, err)
		return
	}
	for k, v := range resp.Headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Corpo)
}

func (s *Servidor) listarDLQ(w http.ResponseWriter, r *http.Request) {
	itens, err := s.Eventos.ListarDLQ(r.Context(), r.URL.Query().Get("status"))
	s.responder(w, r, map[string]any{"itens": itens}, err)
}

func (s *Servidor) reprocessarDLQ(w http.ResponseWriter, r *http.Request) {
	item, err := s.Eventos.Reprocessar(r.Context(), r.PathValue("id"))
	s.responder(w, r, item, err)
}

// ------------------------------------------------------------------ operação

func (s *Servidor) statusConectores(w http.ResponseWriter, _ *http.Request) {
	var lista []any
	for _, c := range s.Conectores.Todos() {
		lista = append(lista, c.Breaker.Snapshot())
	}
	escreverJSON(w, http.StatusOK, map[string]any{"conectores": lista})
}

func (s *Servidor) resetConector(w http.ResponseWriter, r *http.Request) {
	nome := r.PathValue("nome")
	c, ok := s.Conectores.Obter(nome)
	if !ok {
		escreverErro(w, erros.Novo(http.StatusNotFound, "conector_desconhecido", "Conector '"+nome+"' não existe."))
		return
	}
	c.Breaker.Reset()
	s.Log.InfoContext(r.Context(), "circuit breaker fechado manualmente", "conector", nome)
	escreverJSON(w, http.StatusOK, c.Breaker.Snapshot())
}

func (s *Servidor) health(w http.ResponseWriter, r *http.Request) {
	ok := s.Store.Saudavel(r.Context())
	status, codigo := "ok", http.StatusOK
	if !ok {
		status, codigo = "degradado", http.StatusServiceUnavailable
	}
	escreverJSON(w, codigo, map[string]string{"status": status, "implementacao": "go", "store": s.Store.Nome()})
}

func (s *Servidor) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = io.WriteString(w, s.Metricas.Expor())
}

func (s *Servidor) lerContrato() ([]byte, error) {
	return os.ReadFile(filepath.Join(s.ContractDir, "openapi.yaml"))
}

func (s *Servidor) openapiYAML(w http.ResponseWriter, _ *http.Request) {
	dados, err := s.lerContrato()
	if err != nil {
		escreverErro(w, erros.Novo(http.StatusNotFound, "nao_encontrado", "Contrato não encontrado."))
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(dados)
}

func (s *Servidor) openapiJSON(w http.ResponseWriter, _ *http.Request) {
	dados, err := s.lerContrato()
	var doc any
	if err == nil {
		err = yaml.Unmarshal(dados, &doc)
	}
	if err != nil {
		escreverErro(w, erros.Novo(http.StatusNotFound, "nao_encontrado", "Contrato não encontrado."))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

const paginaDocs = `<!DOCTYPE html>
<html lang="pt-BR">
<head>
<meta charset="utf-8">
<title>Hub de Integrações (Go) - Swagger UI</title>
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css">
</head>
<body>
<div id="swagger-ui"></div>
<script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>SwaggerUIBundle({url: "/openapi.json", dom_id: "#swagger-ui"});</script>
</body>
</html>`

func (s *Servidor) docs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, paginaDocs)
}
