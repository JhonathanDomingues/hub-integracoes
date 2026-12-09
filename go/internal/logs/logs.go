// Pacote logs configura o slog em JSON e propaga o request_id pelo context.
//
// O formato é o mesmo da versão Python: {"time","level","msg","request_id",...}.
package logs

import (
	"context"
	"io"
	"log/slog"
	"strings"
)

type chaveRequestID struct{}

// ComRequestID devolve um context que carrega o request_id.
func ComRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, chaveRequestID{}, id)
}

// RequestID lê o request_id do context ("" se não houver).
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(chaveRequestID{}).(string)
	return id
}

// handlerComRequestID acrescenta request_id a todo registro feito com *Context.
type handlerComRequestID struct{ slog.Handler }

func (h handlerComRequestID) Handle(ctx context.Context, r slog.Record) error {
	if id := RequestID(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h handlerComRequestID) WithAttrs(attrs []slog.Attr) slog.Handler {
	return handlerComRequestID{h.Handler.WithAttrs(attrs)}
}

func (h handlerComRequestID) WithGroup(nome string) slog.Handler {
	return handlerComRequestID{h.Handler.WithGroup(nome)}
}

// Novo cria o logger JSON. O horário sai em UTC com milissegundos, como na versão Python.
func Novo(w io.Writer, nivel string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToUpper(nivel) {
	case "DEBUG":
		lvl = slog.LevelDebug
	case "WARN", "WARNING":
		lvl = slog.LevelWarn
	case "ERROR":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: lvl,
		ReplaceAttr: func(grupos []string, a slog.Attr) slog.Attr {
			if len(grupos) == 0 && a.Key == slog.TimeKey {
				return slog.String(slog.TimeKey, a.Value.Time().UTC().Format("2006-01-02T15:04:05.000Z"))
			}
			return a
		},
	})
	return slog.New(handlerComRequestID{base})
}

// Descartar é um logger que não escreve nada (útil em testes).
func Descartar() *slog.Logger { return slog.New(slog.DiscardHandler) }
