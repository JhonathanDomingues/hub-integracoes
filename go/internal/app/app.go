// Pacote app monta o hub completo a partir da configuração.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"

	"hub-integracoes/internal/api"
	"hub-integracoes/internal/conector"
	"hub-integracoes/internal/config"
	"hub-integracoes/internal/consultas"
	"hub-integracoes/internal/eventos"
	"hub-integracoes/internal/metricas"
	"hub-integracoes/internal/rotas"
	"hub-integracoes/internal/store"
)

// AoMudarBreaker registra as transições do circuit breaker (mesmas mensagens da versão Python).
func AoMudarBreaker(log *slog.Logger) func(nome, de, para string, falhas int) {
	return func(nome, de, para string, falhas int) {
		nivel, msg := slog.LevelInfo, "circuit breaker fechado"
		switch para {
		case "open":
			nivel, msg = slog.LevelWarn, "circuit breaker aberto"
		case "half-open":
			msg = "circuit breaker meio-aberto"
		}
		log.Log(context.Background(), nivel, msg, "conector", nome, "de", de, "para", para, "falhas_consecutivas", falhas)
	}
}

// Montar cria o servidor completo. transporte nil usa HTTP de verdade; os testes injetam um.
func Montar(ctx context.Context, cfg config.Config, log *slog.Logger, transporte http.RoundTripper) (*api.Servidor, func(), error) {
	rotasCfg, err := rotas.Carregar(cfg.ArquivoRotas())
	if err != nil {
		return nil, nil, err
	}
	m := metricas.Nova()
	c := conector.NovosConectores(cfg, transporte, m, AoMudarBreaker(log))
	st, err := store.Novo(ctx, cfg.Store, cfg.DatabaseURL, filepath.Join(cfg.ContractDir, "schema.sql"))
	if err != nil {
		return nil, nil, err
	}
	srv := &api.Servidor{
		Consultas:   consultas.Nova(c),
		Eventos:     eventos.Novo(rotasCfg, c, st, m, log, cfg.IdempotenciaTTL),
		Conectores:  c,
		Store:       st,
		Metricas:    m,
		Log:         log,
		ContractDir: cfg.ContractDir,
	}
	m.RegistrarGauge(metricas.Gauge{
		Nome:   "hub_circuit_breaker_estado",
		Ajuda:  "Estado do circuit breaker por conector (0=closed, 1=half-open, 2=open).",
		Rotulo: "conector",
		Coletar: func() map[string]float64 {
			out := map[string]float64{}
			for _, con := range c.Todos() {
				out[con.Nome] = con.Breaker.ValorMetrica()
			}
			return out
		},
	})
	log.Info("hub iniciado", "implementacao", "go", "porta", cfg.Port, "store", st.Nome(), "rotas", len(rotasCfg.Rotas))
	return srv, st.Fechar, nil
}
