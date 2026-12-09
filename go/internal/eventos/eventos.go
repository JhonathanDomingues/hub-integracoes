// Pacote eventos processa POST /eventos/{origem}: assinatura, idempotência,
// roteamento, entrega com retry/breaker e dead-letter queue.
package eventos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"hub-integracoes/internal/conector"
	"hub-integracoes/internal/erros"
	"hub-integracoes/internal/metricas"
	"hub-integracoes/internal/resiliencia"
	"hub-integracoes/internal/rotas"
	"hub-integracoes/internal/store"
)

// Limites de entrada (contrato).
const (
	LimiteCorpo = 256 * 1024
	LimiteChave = 200
)

// RespostaPronta é a resposta já serializada (é o que a idempotência guarda).
type RespostaPronta struct {
	Status  int
	Corpo   []byte
	Headers map[string]string
}

// Entrega é o resultado de um par (rota, destino).
type Entrega struct {
	Rota       string  `json:"rota"`
	Destino    string  `json:"destino"`
	Status     string  `json:"status"`
	Tentativas int     `json:"tentativas"`
	DLQID      *string `json:"dlq_id"`
	Erro       *string `json:"erro"`
}

// Resultado é o corpo da resposta de POST /eventos/{origem}.
type Resultado struct {
	EventoID string    `json:"evento_id"`
	Origem   string    `json:"origem"`
	Evento   string    `json:"evento"`
	Entregas []Entrega `json:"entregas"`
}

// Servico processa eventos.
type Servico struct {
	rotas      *rotas.Config
	conectores *conector.Conectores
	store      store.Store
	metricas   *metricas.Metricas
	log        *slog.Logger
	ttlIdem    time.Duration
}

// Novo cria o serviço e registra um conector (com breaker) por destino.
func Novo(cfg *rotas.Config, c *conector.Conectores, s store.Store, m *metricas.Metricas, log *slog.Logger, ttlIdem time.Duration) *Servico {
	for nome, d := range cfg.Destinos {
		c.RegistrarWebhook(nome, d.URL, time.Duration(d.TimeoutMS)*time.Millisecond)
	}
	return &Servico{rotas: cfg, conectores: c, store: s, metricas: m, log: log, ttlIdem: ttlIdem}
}

// Serializar gera JSON compacto sem escapar <, > e &.
func Serializar(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// NovoUUID gera um UUID v4.
func NovoUUID() string { return store.NovoID() }

// OrigemExiste diz se a origem está configurada (checado antes de ler o corpo).
func (s *Servico) OrigemExiste(origem string) error {
	if _, ok := s.rotas.Origens[origem]; !ok {
		return erros.Novo(http.StatusNotFound, "origem_desconhecida", fmt.Sprintf("Origem '%s' não configurada.", origem))
	}
	return nil
}

// Receber valida e processa um evento. headers usa http.Header (case-insensitive).
func (s *Servico) Receber(ctx context.Context, origem string, corpo []byte, headers http.Header) (*RespostaPronta, error) {
	if err := s.OrigemExiste(origem); err != nil {
		return nil, err
	}
	if len(corpo) > LimiteCorpo {
		return nil, erros.Novo(http.StatusRequestEntityTooLarge, "corpo_muito_grande", "O corpo do evento passa de 256 KiB.")
	}
	if a := s.rotas.Origens[origem].Assinatura; a != nil {
		segredo := os.Getenv(a.SegredoEnv)
		if segredo == "" {
			s.log.ErrorContext(ctx, "segredo de assinatura ausente", "origem", origem, "env", a.SegredoEnv)
			return nil, erros.Novo(http.StatusInternalServerError, "configuracao_invalida", "Segredo de assinatura não configurado no hub.")
		}
		recebida := headers.Get(a.Header)
		if recebida == "" {
			return nil, erros.Novo(http.StatusUnauthorized, "assinatura_ausente", fmt.Sprintf("Header %s obrigatório.", a.Header))
		}
		if !rotas.AssinaturaValida(corpo, segredo, recebida) {
			return nil, erros.Novo(http.StatusUnauthorized, "assinatura_invalida", "Assinatura HMAC não confere.")
		}
	}

	evento, nome, err := decodificar(corpo)
	if err != nil {
		return nil, err
	}

	chave := strings.TrimSpace(headers.Get("Idempotency-Key"))
	if h := s.rotas.Origens[origem].HeaderIdempotencia; chave == "" && h != "" {
		// ex.: X-Delivery-Id do painel-robos, igual em todas as reentregas
		chave = strings.TrimSpace(headers.Get(h))
	}
	if chave == "" {
		return s.processar(ctx, origem, nome, evento)
	}
	if len(chave) > LimiteChave {
		return nil, erros.Novo(http.StatusBadRequest, "idempotency_key_invalida", fmt.Sprintf("Idempotency-Key passa de %d caracteres.", LimiteChave))
	}
	chaveStore := origem + ":" + chave
	soma := sha256.Sum256(corpo)
	hash := hex.EncodeToString(soma[:])
	existente, err := s.store.ReservarIdempotencia(ctx, chaveStore, hash, s.ttlIdem)
	if err != nil {
		return nil, err
	}
	if existente != nil {
		switch {
		case existente.HashCorpo != hash:
			return nil, erros.Novo(http.StatusUnprocessableEntity, "idempotency_key_reutilizada", "Idempotency-Key já usada com outro corpo.")
		case existente.Status != store.Concluido || existente.RespostaCorpo == nil:
			return nil, erros.Novo(http.StatusConflict, "requisicao_em_andamento", "Há uma requisição em andamento com esta chave.")
		}
		s.log.InfoContext(ctx, "idempotencia: resposta reaproveitada", "origem", origem, "chave", chave)
		status := existente.RespostaStatus
		if status == 0 {
			status = http.StatusOK
		}
		return &RespostaPronta{Status: status, Corpo: existente.RespostaCorpo, Headers: map[string]string{"Idempotency-Replayed": "true"}}, nil
	}

	resposta, err := s.processar(ctx, origem, nome, evento)
	if err != nil {
		// contexto novo: a liberação precisa acontecer mesmo se o cliente desconectou
		_ = s.store.LiberarIdempotencia(context.WithoutCancel(ctx), chaveStore)
		return nil, err
	}
	if err := s.store.ConcluirIdempotencia(context.WithoutCancel(ctx), chaveStore, resposta.Status, resposta.Corpo); err != nil {
		return nil, err
	}
	return resposta, nil
}

func decodificar(corpo []byte) (map[string]any, string, error) {
	invalido := erros.Novo(http.StatusBadRequest, "evento_invalido", "Corpo não é um JSON válido.")
	dec := json.NewDecoder(bytes.NewReader(corpo))
	dec.UseNumber()
	var bruto any
	if err := dec.Decode(&bruto); err != nil {
		return nil, "", invalido
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) { // lixo depois do JSON
		return nil, "", invalido
	}
	evento, ok := bruto.(map[string]any)
	nome, okNome := evento["event"].(string)
	if !ok || !okNome || nome == "" {
		return nil, "", erros.Novo(http.StatusBadRequest, "evento_invalido", "O evento precisa ser um objeto com o campo 'event' (texto).")
	}
	return evento, nome, nil
}

type tarefa struct {
	rota    rotas.Rota
	destino string
	payload []byte // nil quando o mapeamento falhou
	erroMap string
}

func (s *Servico) processar(ctx context.Context, origem, nome string, evento map[string]any) (*RespostaPronta, error) {
	eventoID := NovoUUID()
	casadas := s.rotas.RotasPara(origem, nome, evento)
	s.log.InfoContext(ctx, "evento recebido", "origem", origem, "evento", nome, "evento_id", eventoID, "rotas", len(casadas))

	var tarefas []tarefa
	for _, r := range casadas {
		payload, err := rotas.Mapear(evento, r.Mapeamento)
		for _, d := range r.Destinos {
			t := tarefa{rota: r, destino: d}
			if err != nil {
				t.erroMap = err.Error()
			} else {
				t.payload = Serializar(payload)
			}
			tarefas = append(tarefas, t)
		}
	}

	entregas := make([]Entrega, len(tarefas))
	var g errgroup.Group
	for i, t := range tarefas {
		g.Go(func() error {
			entregas[i] = s.entregar(ctx, eventoID, origem, nome, t)
			return nil
		})
	}
	_ = g.Wait() // entregar nunca devolve erro: falhas viram status "dlq"

	corpo := Serializar(Resultado{EventoID: eventoID, Origem: origem, Evento: nome, Entregas: entregas})
	return &RespostaPronta{Status: http.StatusOK, Corpo: corpo, Headers: map[string]string{}}, nil
}

func (s *Servico) enviar(ctx context.Context, destino string, payload []byte, eventoID, rota string) (int, error) {
	con, ok := s.conectores.Webhook(destino)
	if !ok {
		return 0, &resiliencia.Falha{Motivo: "destino_desconhecido"}
	}
	headers := map[string]string{
		"Content-Type":    "application/json",
		"X-Hub-Evento-Id": eventoID,
		// permite ao destino descartar duplicatas (ex.: reentrega pela DLQ)
		"Idempotency-Key": eventoID + ":" + rota + ":" + destino,
	}
	for k, v := range s.rotas.Destinos[destino].Headers {
		headers[k] = v
	}
	return con.PostJSON(ctx, payload, headers)
}

func ptr(s string) *string { return &s }

func (s *Servico) entregar(ctx context.Context, eventoID, origem, evento string, t tarefa) Entrega {
	e := Entrega{Rota: t.rota.Nome, Destino: t.destino, Status: "entregue"}
	if t.payload == nil {
		e.Status, e.Erro = "erro_mapeamento", ptr(t.erroMap)
		s.metricas.Entregas.Inc("destino", t.destino, "status", "erro_mapeamento")
		s.log.WarnContext(ctx, "erro de mapeamento", "rota", t.rota.Nome, "destino", t.destino, "erro", t.erroMap)
		return e
	}
	tentativas, err := s.enviar(ctx, t.destino, t.payload, eventoID, t.rota.Nome)
	e.Tentativas = tentativas
	if err == nil {
		s.metricas.Entregas.Inc("destino", t.destino, "status", "entregue")
		return e
	}
	motivo := err.Error()
	if f := resiliencia.ComoFalha(err); f != nil {
		motivo = f.Motivo
	}
	agora := store.Agora()
	item := store.ItemDLQ{
		ID: NovoUUID(), EventoID: eventoID, Origem: origem, Evento: evento, Rota: t.rota.Nome,
		Destino: t.destino, Payload: t.payload, Tentativas: tentativas, UltimoErro: ptr(motivo),
		Status: store.Pendente, CriadoEm: agora, AtualizadoEm: agora,
	}
	if errStore := s.store.AdicionarDLQ(context.WithoutCancel(ctx), item); errStore != nil {
		s.log.ErrorContext(ctx, "falha ao gravar na DLQ", "err", errStore.Error(), "rota", t.rota.Nome, "destino", t.destino)
	}
	e.Status, e.DLQID, e.Erro = "dlq", ptr(item.ID), ptr(motivo)
	s.metricas.Entregas.Inc("destino", t.destino, "status", "dlq")
	s.log.WarnContext(ctx, "entrega enviada para a DLQ",
		"rota", t.rota.Nome, "destino", t.destino, "motivo", motivo, "tentativas", tentativas, "dlq_id", item.ID)
	return e
}

// ------------------------------------------------------------------ DLQ

// ListarDLQ lista itens; status "", "todos", "pendente" ou "reprocessado".
func (s *Servico) ListarDLQ(ctx context.Context, status string) ([]store.ItemDLQ, error) {
	switch status {
	case "", "todos":
		status = ""
	case store.Pendente, store.Reprocessado:
	default:
		return nil, erros.Novo(http.StatusBadRequest, "status_invalido", "status deve ser pendente, reprocessado ou todos.")
	}
	return s.store.ListarDLQ(ctx, status)
}

// Reprocessar reentrega um item da DLQ.
func (s *Servico) Reprocessar(ctx context.Context, id string) (*store.ItemDLQ, error) {
	item, err := s.store.ObterDLQ(ctx, id)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, erros.Novo(http.StatusNotFound, "dlq_item_nao_encontrado", fmt.Sprintf("Item %s não está na DLQ.", id))
	}
	if item.Status == store.Reprocessado {
		return nil, erros.Novo(http.StatusConflict, "dlq_item_ja_reprocessado", "Este item já foi reentregue.")
	}
	if _, ok := s.rotas.Destinos[item.Destino]; !ok {
		return nil, erros.Novo(http.StatusConflict, "destino_desconhecido", fmt.Sprintf("O destino '%s' não existe mais no routes.yaml.", item.Destino))
	}
	tentativas, errEnvio := s.enviar(ctx, item.Destino, item.Payload, item.EventoID, item.Rota)
	item.Tentativas += tentativas
	item.AtualizadoEm = store.Agora()
	if errEnvio != nil {
		motivo := errEnvio.Error()
		if f := resiliencia.ComoFalha(errEnvio); f != nil {
			motivo = f.Motivo
		}
		item.UltimoErro = ptr(motivo)
		if err := s.store.AtualizarDLQ(context.WithoutCancel(ctx), *item); err != nil {
			return nil, err
		}
		s.metricas.Entregas.Inc("destino", item.Destino, "status", "dlq")
		return nil, &erros.HTTP{
			Status: http.StatusBadGateway, Codigo: "reentrega_falhou",
			Mensagem: "A reentrega falhou; o item continua pendente.",
			Extra:    map[string]any{"id": item.ID, "motivo": motivo},
		}
	}
	item.UltimoErro = nil
	item.Status = store.Reprocessado
	if err := s.store.AtualizarDLQ(context.WithoutCancel(ctx), *item); err != nil {
		return nil, err
	}
	s.metricas.Entregas.Inc("destino", item.Destino, "status", "reprocessado")
	s.log.InfoContext(ctx, "item da DLQ reentregue", "dlq_id", item.ID, "destino", item.Destino)
	return item, nil
}
