// Pacote store persiste idempotência e DLQ.
//
// Duas implementações da mesma interface:
//   - Memoria (padrão, usada nos testes);
//   - Postgres (STORE=postgres), com as tabelas de contract/schema.sql, o mesmo
//     esquema usado pela versão Python.
//
// Cache e circuit breakers ficam fora do store de propósito: são estado local de
// cada instância (perder no restart é aceitável; compartilhar custaria uma ida ao
// banco por chamada).
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Status de idempotência e de itens da DLQ.
const (
	EmAndamento  = "em_andamento"
	Concluido    = "concluido"
	Pendente     = "pendente"
	Reprocessado = "reprocessado"
)

// FormatoData é o formato de data/hora usado na API (UTC, milissegundos).
const FormatoData = "2006-01-02T15:04:05.000Z"

// NovoID gera um UUID v4 (ids de itens da DLQ e de eventos).
func NovoID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // versão 4
	b[8] = (b[8] & 0x3f) | 0x80 // variante RFC 4122
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Agora devolve o horário atual no formato da API.
func Agora() string { return time.Now().UTC().Format(FormatoData) }

// RegistroIdempotencia é o que o store guarda por chave.
type RegistroIdempotencia struct {
	HashCorpo      string
	Status         string
	RespostaStatus int
	RespostaCorpo  []byte
}

// ItemDLQ é uma entrega que esgotou as tentativas.
type ItemDLQ struct {
	ID           string          `json:"id"`
	EventoID     string          `json:"evento_id"`
	Origem       string          `json:"origem"`
	Evento       string          `json:"evento"`
	Rota         string          `json:"rota"`
	Destino      string          `json:"destino"`
	Payload      json.RawMessage `json:"payload"`
	Tentativas   int             `json:"tentativas"`
	UltimoErro   *string         `json:"ultimo_erro"`
	Status       string          `json:"status"`
	CriadoEm     string          `json:"criado_em"`
	AtualizadoEm string          `json:"atualizado_em"`
}

// Store é a interface comum.
type Store interface {
	Nome() string
	Saudavel(ctx context.Context) bool
	Fechar()

	// ReservarIdempotencia devolve (nil, nil) se a reserva foi feita agora; senão, o registro existente.
	ReservarIdempotencia(ctx context.Context, chave, hashCorpo string, ttl time.Duration) (*RegistroIdempotencia, error)
	ConcluirIdempotencia(ctx context.Context, chave string, status int, corpo []byte) error
	LiberarIdempotencia(ctx context.Context, chave string) error

	AdicionarDLQ(ctx context.Context, item ItemDLQ) error
	ListarDLQ(ctx context.Context, status string) ([]ItemDLQ, error) // status "" = todos
	ObterDLQ(ctx context.Context, id string) (*ItemDLQ, error)       // nil se não existir
	AtualizarDLQ(ctx context.Context, item ItemDLQ) error
}

// Novo cria o store pelo tipo ("memory" ou "postgres").
func Novo(ctx context.Context, tipo, databaseURL, schemaSQL string) (Store, error) {
	switch tipo {
	case "memory":
		return NovaMemoria(), nil
	case "postgres":
		if databaseURL == "" {
			return nil, fmt.Errorf("STORE=postgres exige DATABASE_URL")
		}
		return NovoPostgres(ctx, databaseURL, schemaSQL)
	}
	return nil, fmt.Errorf("STORE desconhecido: %q (use memory ou postgres)", tipo)
}

// ------------------------------------------------------------------ memória

type registroMemoria struct {
	expira time.Time
	reg    RegistroIdempotencia
}

// Memoria guarda tudo em mapas protegidos por mutex.
type Memoria struct {
	mu    sync.Mutex
	agora func() time.Time
	idem  map[string]*registroMemoria
	dlq   map[string]ItemDLQ
}

// NovaMemoria cria o store em memória.
func NovaMemoria() *Memoria {
	return &Memoria{agora: time.Now, idem: map[string]*registroMemoria{}, dlq: map[string]ItemDLQ{}}
}

func (m *Memoria) Nome() string                  { return "memory" }
func (m *Memoria) Saudavel(context.Context) bool { return true }
func (m *Memoria) Fechar()                       {}

func (m *Memoria) ReservarIdempotencia(_ context.Context, chave, hash string, ttl time.Duration) (*RegistroIdempotencia, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	agora := m.agora()
	if r, ok := m.idem[chave]; ok && r.expira.After(agora) {
		copia := r.reg
		return &copia, nil
	}
	if len(m.idem) > 10_000 { // limpeza oportunista das chaves expiradas
		for k, r := range m.idem {
			if !r.expira.After(agora) {
				delete(m.idem, k)
			}
		}
	}
	m.idem[chave] = &registroMemoria{expira: agora.Add(ttl), reg: RegistroIdempotencia{HashCorpo: hash, Status: EmAndamento}}
	return nil, nil
}

func (m *Memoria) ConcluirIdempotencia(_ context.Context, chave string, status int, corpo []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.idem[chave]; ok {
		r.reg.Status, r.reg.RespostaStatus, r.reg.RespostaCorpo = Concluido, status, corpo
	}
	return nil
}

func (m *Memoria) LiberarIdempotencia(_ context.Context, chave string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.idem, chave)
	return nil
}

func (m *Memoria) AdicionarDLQ(_ context.Context, item ItemDLQ) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dlq[item.ID] = item
	return nil
}

func (m *Memoria) ListarDLQ(_ context.Context, status string) ([]ItemDLQ, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ItemDLQ{}
	for _, item := range m.dlq {
		if status == "" || item.Status == status {
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CriadoEm != out[j].CriadoEm {
			return out[i].CriadoEm < out[j].CriadoEm
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *Memoria) ObterDLQ(_ context.Context, id string) (*ItemDLQ, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.dlq[id]
	if !ok {
		return nil, nil
	}
	return &item, nil
}

func (m *Memoria) AtualizarDLQ(_ context.Context, item ItemDLQ) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dlq[item.ID] = item
	return nil
}
