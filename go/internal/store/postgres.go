package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres implementa Store com pgx (contract/schema.sql).
type Postgres struct{ pool *pgxpool.Pool }

// NovoPostgres conecta, aplica o esquema (idempotente) e devolve o store.
func NovoPostgres(ctx context.Context, dsn, schemaSQL string) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL inválida: %w", err)
	}
	cfg.MaxConns = 10
	ctxConexao, cancelar := context.WithTimeout(ctx, 15*time.Second)
	defer cancelar()
	pool, err := pgxpool.NewWithConfig(ctxConexao, cfg)
	if err != nil {
		return nil, err
	}
	// espera o banco subir (útil no docker compose)
	for {
		if err = pool.Ping(ctxConexao); err == nil {
			break
		}
		select {
		case <-ctxConexao.Done():
			pool.Close()
			return nil, fmt.Errorf("postgres indisponível: %w", err)
		case <-time.After(500 * time.Millisecond):
		}
	}
	esquema, err := os.ReadFile(schemaSQL)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if _, err := pool.Exec(ctx, string(esquema)); err != nil {
		pool.Close()
		return nil, fmt.Errorf("aplicando schema.sql: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Nome() string { return "postgres" }
func (p *Postgres) Fechar()      { p.pool.Close() }

func (p *Postgres) Saudavel(ctx context.Context) bool {
	ctx, cancelar := context.WithTimeout(ctx, 2*time.Second)
	defer cancelar()
	return p.pool.Ping(ctx) == nil
}

func (p *Postgres) ReservarIdempotencia(ctx context.Context, chave, hash string, ttl time.Duration) (*RegistroIdempotencia, error) {
	// Insere ou "toma" uma chave expirada; se a linha voltar, a reserva é nossa.
	var devolvida string
	err := p.pool.QueryRow(ctx, `
		INSERT INTO idempotencia (chave, hash_corpo, status, expira_em)
		VALUES ($1, $2, 'em_andamento', now() + make_interval(secs => $3))
		ON CONFLICT (chave) DO UPDATE
		   SET hash_corpo = EXCLUDED.hash_corpo, status = 'em_andamento',
		       resposta_status = NULL, resposta_corpo = NULL,
		       criado_em = now(), expira_em = EXCLUDED.expira_em
		 WHERE idempotencia.expira_em <= now()
		RETURNING chave`, chave, hash, ttl.Seconds()).Scan(&devolvida)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var (
		reg    RegistroIdempotencia
		status *int
		corpo  *string
	)
	err = p.pool.QueryRow(ctx,
		`SELECT hash_corpo, status, resposta_status, resposta_corpo FROM idempotencia WHERE chave = $1`, chave,
	).Scan(&reg.HashCorpo, &reg.Status, &status, &corpo)
	if errors.Is(err, pgx.ErrNoRows) { // expirou e sumiu entre as consultas: trate como em andamento
		return &RegistroIdempotencia{HashCorpo: hash, Status: EmAndamento}, nil
	}
	if err != nil {
		return nil, err
	}
	if status != nil {
		reg.RespostaStatus = *status
	}
	if corpo != nil {
		reg.RespostaCorpo = []byte(*corpo)
	}
	return &reg, nil
}

func (p *Postgres) ConcluirIdempotencia(ctx context.Context, chave string, status int, corpo []byte) error {
	_, err := p.pool.Exec(ctx,
		`UPDATE idempotencia SET status = 'concluido', resposta_status = $1, resposta_corpo = $2 WHERE chave = $3`,
		status, string(corpo), chave)
	return err
}

func (p *Postgres) LiberarIdempotencia(ctx context.Context, chave string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM idempotencia WHERE chave = $1 AND status = 'em_andamento'`, chave)
	return err
}

func (p *Postgres) AdicionarDLQ(ctx context.Context, i ItemDLQ) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO dlq (id, evento_id, origem, evento, rota, destino, payload, tentativas,
		                 ultimo_erro, status, criado_em, atualizado_em)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		i.ID, i.EventoID, i.Origem, i.Evento, i.Rota, i.Destino, string(i.Payload), i.Tentativas,
		i.UltimoErro, i.Status, data(i.CriadoEm), data(i.AtualizadoEm))
	return err
}

// data converte o texto da API em time.Time (ou agora, se vier vazio/inválido).
func data(s string) time.Time {
	t, err := time.Parse(FormatoData, s)
	if err != nil {
		return time.Now().UTC()
	}
	return t
}

const colunasDLQ = `id, evento_id, origem, evento, rota, destino, payload, tentativas, ultimo_erro, status, criado_em, atualizado_em`

func lerItem(row pgx.Row) (*ItemDLQ, error) {
	var (
		i                  ItemDLQ
		payload            string
		criado, atualizado time.Time
	)
	if err := row.Scan(&i.ID, &i.EventoID, &i.Origem, &i.Evento, &i.Rota, &i.Destino, &payload,
		&i.Tentativas, &i.UltimoErro, &i.Status, &criado, &atualizado); err != nil {
		return nil, err
	}
	i.Payload = []byte(payload)
	i.CriadoEm = criado.UTC().Format(FormatoData)
	i.AtualizadoEm = atualizado.UTC().Format(FormatoData)
	return &i, nil
}

func (p *Postgres) ListarDLQ(ctx context.Context, status string) ([]ItemDLQ, error) {
	consulta := `SELECT ` + colunasDLQ + ` FROM dlq WHERE ($1 = '' OR status = $1) ORDER BY criado_em, id LIMIT 1000`
	rows, err := p.pool.Query(ctx, consulta, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ItemDLQ{}
	for rows.Next() {
		i, err := lerItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *i)
	}
	return out, rows.Err()
}

func (p *Postgres) ObterDLQ(ctx context.Context, id string) (*ItemDLQ, error) {
	i, err := lerItem(p.pool.QueryRow(ctx, `SELECT `+colunasDLQ+` FROM dlq WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return i, err
}

func (p *Postgres) AtualizarDLQ(ctx context.Context, i ItemDLQ) error {
	_, err := p.pool.Exec(ctx,
		`UPDATE dlq SET tentativas = $1, ultimo_erro = $2, status = $3, atualizado_em = $4 WHERE id = $5`,
		i.Tentativas, i.UltimoErro, i.Status, data(i.AtualizadoEm), i.ID)
	return err
}
