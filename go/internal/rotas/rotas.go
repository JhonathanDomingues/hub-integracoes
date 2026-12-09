// Pacote rotas carrega o contract/routes.yaml e aplica o mapeamento de campos.
//
// O mapeamento é declarativo: cada regra escreve um dot-path de saída a partir de
// um dot-path de entrada ("de"), de uma constante ("valor") ou de um "template",
// com transformações opcionais (upper, lower, data). As regras de conversão para
// texto e de datas são as mesmas da versão Python, para que o mesmo evento gere
// exatamente o mesmo corpo de entrega nas duas implementações.
package rotas

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ErroMapeamento indica que um evento não pôde ser mapeado (ex.: data inválida).
// A mensagem é a mesma da versão Python e aparece no campo "erro" da entrega.
type ErroMapeamento struct{ Msg string }

func (e *ErroMapeamento) Error() string { return e.Msg }

func erroMapeamento(formato string, args ...any) error {
	return &ErroMapeamento{Msg: fmt.Sprintf(formato, args...)}
}

// Assinatura configura a verificação HMAC de uma origem.
type Assinatura struct {
	Tipo       string `yaml:"tipo"`
	Header     string `yaml:"header"`
	SegredoEnv string `yaml:"segredo_env"`
}

// Origem é quem pode enviar eventos.
type Origem struct {
	Descricao  string      `yaml:"descricao"`
	Assinatura *Assinatura `yaml:"assinatura"`
	// HeaderIdempotencia é usado como chave de idempotência quando não vier Idempotency-Key.
	HeaderIdempotencia string `yaml:"header_idempotencia"`
}

// Destino é um webhook de entrega.
type Destino struct {
	Tipo      string            `yaml:"tipo"`
	URL       string            `yaml:"url"`
	TimeoutMS int               `yaml:"timeout_ms"`
	Headers   map[string]string `yaml:"headers"`
}

// Regra é uma linha do mapeamento.
type Regra struct {
	Para        string `yaml:"para"`
	De          string `yaml:"de"`
	Valor       any    `yaml:"valor"`
	Template    string `yaml:"template"`
	Transformar string `yaml:"transformar"`
	Formato     string `yaml:"formato"`
	Padrao      any    `yaml:"padrao"`

	temValor    bool
	temTemplate bool
	temDe       bool
}

// UnmarshalYAML registra quais campos vieram (valor: null é diferente de ausente).
func (r *Regra) UnmarshalYAML(no *yaml.Node) error {
	type bruta Regra
	var b bruta
	if err := no.Decode(&b); err != nil {
		return err
	}
	*r = Regra(b)
	for i := 0; i+1 < len(no.Content); i += 2 {
		switch no.Content[i].Value {
		case "valor":
			r.temValor = true
		case "template":
			r.temTemplate = true
		case "de":
			r.temDe = true
		case "para", "transformar", "formato", "padrao":
		default:
			return fmt.Errorf("regra '%s': campo desconhecido '%s'", r.Para, no.Content[i].Value)
		}
	}
	return nil
}

// Rota liga origem + evento a destinos.
type Rota struct {
	Nome       string         `yaml:"nome"`
	Origem     string         `yaml:"origem"`
	Evento     string         `yaml:"evento"`
	Destinos   []string       `yaml:"destinos"`
	Filtro     map[string]any `yaml:"filtro"`
	Mapeamento []Regra        `yaml:"mapeamento"`
}

// Config é o routes.yaml inteiro.
type Config struct {
	Versao   int                `yaml:"versao"`
	Origens  map[string]Origem  `yaml:"origens"`
	Destinos map[string]Destino `yaml:"destinos"`
	Rotas    []Rota             `yaml:"rotas"`
}

var varAmbiente = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// ExpandirAmbiente expande ${VAR} e ${VAR:-padrão} (padrão vale para ausente ou vazia).
func ExpandirAmbiente(s string) string {
	return varAmbiente.ReplaceAllStringFunc(s, func(m string) string {
		g := varAmbiente.FindStringSubmatch(m)
		if v := os.Getenv(g[1]); v != "" {
			return v
		}
		return g[2]
	})
}

// Carregar lê e valida o arquivo.
func Carregar(caminho string) (*Config, error) {
	dados, err := os.ReadFile(caminho)
	if err != nil {
		return nil, fmt.Errorf("routes.yaml inválido (%s): %w", caminho, err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(dados))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("routes.yaml inválido (%s): %w", caminho, err)
	}
	if err := c.validar(); err != nil {
		return nil, fmt.Errorf("routes.yaml inválido (%s): %w", caminho, err)
	}
	for nome, d := range c.Destinos {
		d.URL = ExpandirAmbiente(d.URL)
		for k, v := range d.Headers {
			d.Headers[k] = ExpandirAmbiente(v)
		}
		c.Destinos[nome] = d
	}
	return &c, nil
}

func (c *Config) validar() error {
	for nome, o := range c.Origens {
		if a := o.Assinatura; a != nil {
			if a.Tipo != "hmac-sha256" || a.SegredoEnv == "" {
				return fmt.Errorf("origem '%s': assinatura exige tipo hmac-sha256 e segredo_env", nome)
			}
			if a.Header == "" {
				a.Header = "X-Signature"
			}
		}
	}
	for nome, d := range c.Destinos {
		if d.Tipo != "webhook" || d.URL == "" || d.TimeoutMS < 0 {
			return fmt.Errorf("destino '%s': tipo deve ser webhook e url é obrigatória", nome)
		}
	}
	vistos := map[string]bool{}
	for _, r := range c.Rotas {
		if vistos[r.Nome] {
			return fmt.Errorf("rota duplicada: %s", r.Nome)
		}
		vistos[r.Nome] = true
		if _, ok := c.Origens[r.Origem]; !ok {
			return fmt.Errorf("rota '%s': origem desconhecida '%s'", r.Nome, r.Origem)
		}
		if len(r.Destinos) == 0 || len(r.Mapeamento) == 0 {
			return fmt.Errorf("rota '%s': destinos e mapeamento são obrigatórios", r.Nome)
		}
		for _, d := range r.Destinos {
			if _, ok := c.Destinos[d]; !ok {
				return fmt.Errorf("rota '%s': destino desconhecido '%s'", r.Nome, d)
			}
		}
		for _, regra := range r.Mapeamento {
			if err := regra.validar(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r Regra) validar() error {
	fontes := 0
	for _, tem := range []bool{r.temDe, r.temValor, r.temTemplate} {
		if tem {
			fontes++
		}
	}
	if r.Para == "" || fontes != 1 {
		return fmt.Errorf("regra '%s': use exatamente um entre 'de', 'valor' e 'template'", r.Para)
	}
	switch r.Transformar {
	case "", "upper", "lower":
	case "data":
		if r.Formato == "" {
			return fmt.Errorf("regra '%s': transformar=data exige 'formato'", r.Para)
		}
		return ValidarFormatoData(r.Formato)
	default:
		return fmt.Errorf("regra '%s': transformação desconhecida '%s'", r.Para, r.Transformar)
	}
	return nil
}

// Casa diz se a rota vale para o evento.
func (r Rota) Casa(origem, evento string, corpo map[string]any) bool {
	if r.Origem != origem || (r.Evento != evento && r.Evento != "*") {
		return false
	}
	for caminho, esperado := range r.Filtro {
		v, ok := Obter(corpo, caminho)
		if !ok || ComoTexto(v) != ComoTexto(esperado) {
			return false
		}
	}
	return true
}

// RotasPara devolve as rotas que casam, na ordem do arquivo.
func (c *Config) RotasPara(origem, evento string, corpo map[string]any) []Rota {
	var out []Rota
	for _, r := range c.Rotas {
		if r.Casa(origem, evento, corpo) {
			out = append(out, r)
		}
	}
	return out
}

// ------------------------------------------------------------------ assinatura

// AssinaturaValida compara o HMAC-SHA256 hex do corpo em tempo constante; aceita "sha256=".
func AssinaturaValida(corpo []byte, segredo, recebida string) bool {
	recebida = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(recebida)), "sha256=")
	mac := hmac.New(sha256.New, []byte(segredo))
	mac.Write(corpo)
	esperada := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(esperada), []byte(recebida))
}

// ------------------------------------------------------------------ mapeamento

// Obter lê um dot-path ("run.robot_nome", "itens.0.id").
func Obter(dados any, caminho string) (any, bool) {
	atual := dados
	for _, parte := range strings.Split(caminho, ".") {
		switch v := atual.(type) {
		case map[string]any:
			proximo, ok := v[parte]
			if !ok {
				return nil, false
			}
			atual = proximo
		case []any:
			i, err := strconv.Atoi(parte)
			if err != nil || i < 0 || i >= len(v) || !soDigitos(parte) {
				return nil, false
			}
			atual = v[i]
		default:
			return nil, false
		}
	}
	return atual, true
}

func soDigitos(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func definir(destino map[string]any, caminho string, valor any) error {
	partes := strings.Split(caminho, ".")
	atual := destino
	for _, parte := range partes[:len(partes)-1] {
		proximo, ok := atual[parte]
		if !ok {
			novo := map[string]any{}
			atual[parte] = novo
			atual = novo
			continue
		}
		m, ok := proximo.(map[string]any)
		if !ok {
			return erroMapeamento("conflito ao escrever '%s'", caminho)
		}
		atual = m
	}
	atual[partes[len(partes)-1]] = valor
	return nil
}

// ComoTexto converte um valor JSON em texto (regra idêntica à da versão Python).
func ComoTexto(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "false"
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number: // o decoder usa UseNumber para não perder precisão em inteiros grandes
		if inteiroJSON.MatchString(string(x)) {
			return string(x) // inteiro de qualquer tamanho, como o int do Python
		}
		if f, err := x.Float64(); err == nil {
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
		return x.String()
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalizarYAML(v)); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// normalizarYAML converte map[any]any (do YAML) em map[string]any para virar JSON.
func normalizarYAML(v any) any {
	switch x := v.(type) {
	case map[any]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[fmt.Sprint(k)] = normalizarYAML(val)
		}
		return m
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = normalizarYAML(val)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizarYAML(val)
		}
		return out
	}
	return v
}

var inteiroJSON = regexp.MustCompile(`^-?[0-9]+$`)

var dataISO = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})?)?$`)

// ValidarFormatoData aceita só %Y %m %d %H %M %S e %%.
func ValidarFormatoData(formato string) error {
	for i := 0; i < len(formato); i++ {
		if formato[i] != '%' {
			continue
		}
		if i+1 >= len(formato) || !strings.ContainsRune("YmdHMS%", rune(formato[i+1])) {
			return fmt.Errorf("formato de data inválido: %q (use %%Y %%m %%d %%H %%M %%S %%%%)", formato)
		}
		i++
	}
	return nil
}

// FormatarData converte uma data ISO 8601 mantendo o fuso original.
func FormatarData(valor any, formato string) (string, error) {
	s, ok := valor.(string)
	m := dataISO.FindStringSubmatch(s)
	if !ok || m == nil {
		return "", erroMapeamento("data inválida: %s", reprPython(valor))
	}
	n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
	ano, mes, dia, hora, minuto, segundo := n(1), n(2), n(3), n(4), n(5), n(6)
	t := time.Date(ano, time.Month(mes), dia, hora, minuto, segundo, 0, time.UTC)
	// time.Date normaliza 30/02 para 02/03; aqui isso é erro.
	if t.Year() != ano || int(t.Month()) != mes || t.Day() != dia || hora > 23 || minuto > 59 || segundo > 59 {
		return "", erroMapeamento("data inválida: %s", reprPython(valor))
	}
	if fuso := m[8]; fuso != "" && fuso != "Z" {
		h, _ := strconv.Atoi(fuso[1:3])
		mi, _ := strconv.Atoi(fuso[4:6])
		if h > 23 || mi > 59 {
			return "", erroMapeamento("fuso inválido: %s", reprPython(valor))
		}
	}
	partes := map[byte]string{
		'Y': fmt.Sprintf("%04d", ano), 'm': fmt.Sprintf("%02d", mes), 'd': fmt.Sprintf("%02d", dia),
		'H': fmt.Sprintf("%02d", hora), 'M': fmt.Sprintf("%02d", minuto), 'S': fmt.Sprintf("%02d", segundo), '%': "%",
	}
	var b strings.Builder
	for i := 0; i < len(formato); i++ {
		if formato[i] == '%' && i+1 < len(formato) {
			b.WriteString(partes[formato[i+1]])
			i++
			continue
		}
		b.WriteByte(formato[i])
	}
	return b.String(), nil
}

// reprPython imita o repr() do Python na mensagem de erro (mensagens iguais nas duas versões).
func reprPython(v any) string {
	if s, ok := v.(string); ok {
		return "'" + s + "'"
	}
	return ComoTexto(v)
}

func transformar(v any, r Regra) (any, error) {
	if v == nil || r.Transformar == "" {
		return v, nil
	}
	switch r.Transformar {
	case "upper":
		return strings.ToUpper(ComoTexto(v)), nil
	case "lower":
		return strings.ToLower(ComoTexto(v)), nil
	}
	return FormatarData(v, r.Formato)
}

var marcador = regexp.MustCompile(`\{([^{}]+)\}`)

// Mapear aplica as regras ao evento e devolve o corpo de saída.
func Mapear(evento map[string]any, regras []Regra) (map[string]any, error) {
	saida := map[string]any{}
	for _, r := range regras {
		var valor any
		var err error
		switch {
		case r.temTemplate:
			valor = marcador.ReplaceAllStringFunc(r.Template, func(m string) string {
				v, _ := Obter(evento, strings.TrimSpace(m[1:len(m)-1]))
				return ComoTexto(v)
			})
			valor, err = transformar(valor, r)
		case r.temDe:
			v, ok := Obter(evento, r.De)
			if !ok || v == nil {
				valor = normalizarYAML(r.Padrao)
			} else {
				valor, err = transformar(v, r)
			}
		default:
			valor = normalizarYAML(r.Valor)
		}
		if err != nil {
			return nil, err
		}
		if err := definir(saida, r.Para, valor); err != nil {
			return nil, err
		}
	}
	return saida, nil
}

// NovaRegra monta uma regra em código (usado nos testes).
func NovaRegra(para string, campos map[string]any) Regra {
	r := Regra{Para: para}
	if v, ok := campos["de"]; ok {
		r.De, r.temDe = v.(string), true
	}
	if v, ok := campos["valor"]; ok {
		r.Valor, r.temValor = v, true
	}
	if v, ok := campos["template"]; ok {
		r.Template, r.temTemplate = v.(string), true
	}
	if v, ok := campos["transformar"]; ok {
		r.Transformar = v.(string)
	}
	if v, ok := campos["formato"]; ok {
		r.Formato = v.(string)
	}
	if v, ok := campos["padrao"]; ok {
		r.Padrao = v
	}
	return r
}

// Validar expõe a validação de uma regra avulsa (testes).
func (r Regra) Validar() error { return r.validar() }
