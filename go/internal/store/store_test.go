package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// stores devolve a memória sempre e o Postgres se TEST_DATABASE_URL existir.
func stores(t *testing.T) map[string]Store {
	t.Helper()
	out := map[string]Store{"memory": NovaMemoria()}
	if dsn := os.Getenv("TEST_DATABASE_URL"); dsn != "" {
		pg, err := NovoPostgres(context.Background(), dsn, filepath.Join("..", "..", "..", "contract", "schema.sql"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pg.Fechar)
		out["postgres"] = pg
	}
	return out
}

func TestIdempotencia(t *testing.T) {
	ctx := context.Background()
	for nome, s := range stores(t) {
		t.Run(nome, func(t *testing.T) {
			chave := "teste:" + NovoID()
			if reg, err := s.ReservarIdempotencia(ctx, chave, "h1", time.Minute); err != nil || reg != nil {
				t.Fatalf("reserva: %v %v", reg, err)
			}
			if reg, _ := s.ReservarIdempotencia(ctx, chave, "h1", time.Minute); reg == nil || reg.Status != EmAndamento {
				t.Fatalf("deveria estar em andamento: %+v", reg)
			}
			_ = s.ConcluirIdempotencia(ctx, chave, 200, []byte(`{"ok":true}`))
			reg, _ := s.ReservarIdempotencia(ctx, chave, "h1", time.Minute)
			if reg.Status != Concluido || reg.RespostaStatus != 200 || string(reg.RespostaCorpo) != `{"ok":true}` {
				t.Fatalf("%+v", reg)
			}

			curta := "teste:" + NovoID()
			_, _ = s.ReservarIdempotencia(ctx, curta, "h", 50*time.Millisecond)
			time.Sleep(100 * time.Millisecond)
			if reg, _ := s.ReservarIdempotencia(ctx, curta, "h2", time.Minute); reg != nil {
				t.Fatal("chave expirada deveria poder ser reservada de novo")
			}
			_ = s.LiberarIdempotencia(ctx, curta)
			if reg, _ := s.ReservarIdempotencia(ctx, curta, "h", time.Minute); reg != nil {
				t.Fatal("chave liberada deveria poder ser reservada de novo")
			}
		})
	}
}

func TestReservaConcorrenteSoUmVence(t *testing.T) {
	ctx := context.Background()
	for nome, s := range stores(t) {
		t.Run(nome, func(t *testing.T) {
			chave := "teste:" + NovoID()
			var (
				wg       sync.WaitGroup
				mu       sync.Mutex
				vencedor int
			)
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					reg, err := s.ReservarIdempotencia(ctx, chave, "h", time.Minute)
					if err == nil && reg == nil {
						mu.Lock()
						vencedor++
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			if vencedor != 1 {
				t.Fatalf("%d reservas venceram", vencedor)
			}
		})
	}
}

func TestDLQ(t *testing.T) {
	ctx := context.Background()
	for nome, s := range stores(t) {
		t.Run(nome, func(t *testing.T) {
			erro := "http_500"
			agora := Agora()
			item := ItemDLQ{ID: NovoID(), EventoID: "e", Origem: "o", Evento: "ev", Rota: "r", Destino: "d",
				Payload: json.RawMessage(`{"text":"olá"}`), Tentativas: 3, UltimoErro: &erro, Status: Pendente,
				CriadoEm: agora, AtualizadoEm: agora}
			if err := s.AdicionarDLQ(ctx, item); err != nil {
				t.Fatal(err)
			}
			lido, err := s.ObterDLQ(ctx, item.ID)
			if err != nil || lido == nil || string(lido.Payload) != `{"text":"olá"}` || lido.CriadoEm != agora {
				t.Fatalf("%+v %v", lido, err)
			}
			lido.Status, lido.Tentativas, lido.UltimoErro = Reprocessado, 4, nil
			_ = s.AtualizarDLQ(ctx, *lido)
			pendentes, _ := s.ListarDLQ(ctx, Pendente)
			for _, p := range pendentes {
				if p.ID == item.ID {
					t.Fatal("não deveria estar pendente")
				}
			}
			if nada, err := s.ObterDLQ(ctx, "nao-existe"); nada != nil || err != nil {
				t.Fatalf("%v %v", nada, err)
			}
		})
	}
}

func TestNovo(t *testing.T) {
	if s, err := Novo(context.Background(), "memory", "", ""); err != nil || s.Nome() != "memory" {
		t.Fatal(err)
	}
	if _, err := Novo(context.Background(), "postgres", "", ""); err == nil {
		t.Fatal("postgres sem DATABASE_URL deveria falhar")
	}
	if _, err := Novo(context.Background(), "redis", "", ""); err == nil {
		t.Fatal("tipo desconhecido deveria falhar")
	}
}
