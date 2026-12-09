// Comando hub: implementação Go do hub de integrações.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"hub-integracoes/internal/app"
	"hub-integracoes/internal/config"
	"hub-integracoes/internal/logs"
)

func main() {
	cfg := config.DoAmbiente()
	log := logs.Novo(os.Stdout, cfg.LogLevel)
	if err := executar(cfg, log); err != nil {
		log.Error("falha ao iniciar", "err", err.Error())
		os.Exit(1)
	}
}

func executar(cfg config.Config, log *slog.Logger) error {
	ctx, parar := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer parar()

	srv, fechar, err := app.Montar(ctx, cfg, log, nil)
	if err != nil {
		return err
	}
	defer fechar()

	httpSrv := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	erroServidor := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			erroServidor <- err
		}
		close(erroServidor)
	}()

	select {
	case err := <-erroServidor:
		return fmt.Errorf("servidor: %w", err)
	case <-ctx.Done():
	}
	desligar, cancelar := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelar()
	if err := httpSrv.Shutdown(desligar); err != nil {
		log.Error("falha ao encerrar", "err", err.Error())
	}
	log.Info("hub encerrado")
	return nil
}
