// Pacote resiliencia tem as primitivas de confiabilidade: erro classificado,
// retry com backoff e jitter, circuit breaker e cache TTL.
//
// As regras são as mesmas da versão Python (python/hub/resiliencia.py):
//
//   - Transitório (vale retry e conta para o breaker): timeout, erro de conexão,
//     HTTP 429 e 5xx.
//   - Permanente: outros 4xx, resposta inválida e breaker aberto.
//   - Retry: até N tentativas, backoff exponencial com full jitter
//     (espera = aleatório(0, min(máx, base * 2^i))).
//   - Breaker: abre após "limite" falhas transitórias consecutivas; depois do
//     cooldown deixa passar uma única sonda (half-open); sucesso fecha, falha reabre.
package resiliencia

import (
	"errors"
	"fmt"
	"time"
)

// Falha é um erro de chamada a serviço externo, já classificado.
type Falha struct {
	Motivo      string // timeout, conexao, http_500, circuito_aberto, resposta_invalida...
	Transitoria bool
	Status      int
	Tentativas  int
	// Restante só é preenchido quando Motivo == "circuito_aberto".
	Restante time.Duration
}

func (f *Falha) Error() string { return f.Motivo }

// FalhaDeStatus classifica um status HTTP de erro.
func FalhaDeStatus(status int) *Falha {
	return &Falha{Motivo: fmt.Sprintf("http_%d", status), Transitoria: status == 429 || status >= 500, Status: status}
}

// ComoFalha extrai *Falha de um erro (nil se não for).
func ComoFalha(err error) *Falha {
	var f *Falha
	if errors.As(err, &f) {
		return f
	}
	return nil
}
