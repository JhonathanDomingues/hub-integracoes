package resiliencia

import (
	"context"
	"math/rand/v2"
	"time"
)

// PoliticaRetry define tentativas e backoff.
type PoliticaRetry struct {
	Tentativas int
	Base       time.Duration
	Max        time.Duration
	// Aleatorio devolve um número em [0,1); nil usa math/rand. Injetável nos testes.
	Aleatorio func() float64
	// Dormir espera d ou até o ctx acabar; nil usa um timer. Injetável nos testes.
	Dormir func(ctx context.Context, d time.Duration) error
}

func dormir(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Espera calcula o backoff depois da tentativa i (0-based), com full jitter.
func (p PoliticaRetry) Espera(i int) time.Duration {
	aleatorio := p.Aleatorio
	if aleatorio == nil {
		aleatorio = rand.Float64
	}
	teto := p.Base << i
	if teto > p.Max || teto <= 0 {
		teto = p.Max
	}
	return time.Duration(aleatorio() * float64(teto))
}

// Executar roda op com retry e devolve quantas tentativas usou.
// Só repete *Falha transitória; qualquer outro erro (ex.: ctx cancelado) sai na hora.
func (p PoliticaRetry) Executar(ctx context.Context, op func(ctx context.Context) error) (int, error) {
	espera := p.Dormir
	if espera == nil {
		espera = dormir
	}
	tentativas := max(1, p.Tentativas)
	for i := 0; i < tentativas; i++ {
		err := op(ctx)
		if err == nil {
			return i + 1, nil
		}
		f := ComoFalha(err)
		if f == nil {
			return i + 1, err
		}
		f.Tentativas = i + 1
		if !f.Transitoria || i == tentativas-1 {
			return i + 1, f
		}
		if errCtx := espera(ctx, p.Espera(i)); errCtx != nil {
			return i + 1, errCtx
		}
	}
	panic("inalcançável")
}
