// Pacote erros define o erro de API, que vira {"erro","mensagem",...} na resposta.
package erros

import "fmt"

// HTTP é um erro de negócio com status HTTP e código estável (parte do contrato).
type HTTP struct {
	Status   int
	Codigo   string
	Mensagem string
	Extra    map[string]any
	Headers  map[string]string
}

func (e *HTTP) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Codigo, e.Mensagem) }

// Novo cria um erro HTTP simples.
func Novo(status int, codigo, mensagem string) *HTTP {
	return &HTTP{Status: status, Codigo: codigo, Mensagem: mensagem}
}

// Corpo devolve o mapa que é serializado como JSON.
func (e *HTTP) Corpo() map[string]any {
	corpo := map[string]any{"erro": e.Codigo, "mensagem": e.Mensagem}
	for k, v := range e.Extra {
		corpo[k] = v
	}
	return corpo
}
