// Pacote consultas implementa /empresas/{cnpj}, /cep/{cep} e /feriados/{ano}.
//
// A parte interessante é a corrida de CEP: BrasilAPI e ViaCEP são chamadas em
// paralelo e o primeiro **sucesso** vence (uma falha rápida não vence, só tira a
// fonte da disputa). Na agregação, a chamada da BrasilAPI continua mesmo se a
// ViaCEP vencer, porque só ela traz coordenadas para buscar o clima.
package consultas

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"hub-integracoes/internal/conector"
	"hub-integracoes/internal/erros"
	"hub-integracoes/internal/resiliencia"
	"hub-integracoes/internal/validacao"
)

// Nomes das fontes (contrato).
const (
	FonteCNPJ          = "brasilapi:cnpj"
	FonteBrasilAPICEP  = "brasilapi:cep"
	FonteViaCEP        = "viacep"
	FonteClima         = "open-meteo"
	fonteFeriados      = "brasilapi:feriados"
	parametrosClimaCur = "temperature_2m,wind_speed_10m,weather_code"
)

// Endereco é a resposta de /cep e a base do endereço de /empresas.
type Endereco struct {
	CEP        *string  `json:"cep"`
	Logradouro *string  `json:"logradouro"`
	Bairro     *string  `json:"bairro"`
	Municipio  *string  `json:"municipio"`
	UF         *string  `json:"uf"`
	Latitude   *float64 `json:"latitude"`
	Longitude  *float64 `json:"longitude"`
	Fonte      string   `json:"fonte"`
}

// EnderecoEmpresa acrescenta número e complemento (vindos do CNPJ).
type EnderecoEmpresa struct {
	Endereco
	Numero      *string `json:"numero"`
	Complemento *string `json:"complemento"`
}

// Clima vem da Open-Meteo.
type Clima struct {
	TemperaturaC float64 `json:"temperatura_c"`
	VentoKmh     float64 `json:"vento_kmh"`
	CodigoTempo  int     `json:"codigo_tempo"`
	Descricao    string  `json:"descricao"`
	Horario      string  `json:"horario"`
	Fonte        string  `json:"fonte"`
}

// ErroFonte descreve uma fonte secundária que falhou.
type ErroFonte struct {
	Fonte  string `json:"fonte"`
	Motivo string `json:"motivo"`
}

// Empresa é a resposta unificada de /empresas/{cnpj}.
type Empresa struct {
	CNPJ         string          `json:"cnpj"`
	RazaoSocial  string          `json:"razao_social"`
	NomeFantasia *string         `json:"nome_fantasia"`
	Situacao     string          `json:"situacao"`
	Endereco     EnderecoEmpresa `json:"endereco"`
	Clima        *Clima          `json:"clima"`
	Fontes       []string        `json:"fontes"`
	Erros        []ErroFonte     `json:"erros"`
	Parcial      bool            `json:"parcial"`
}

// Feriado e Feriados formam a resposta de /feriados/{ano}.
type Feriado struct {
	Data string `json:"data"`
	Nome string `json:"nome"`
	Tipo string `json:"tipo"`
}

// Feriados é a resposta de /feriados/{ano}.
type Feriados struct {
	Ano      int       `json:"ano"`
	Feriados []Feriado `json:"feriados"`
	Fonte    string    `json:"fonte"`
}

var descricoesWMO = map[int]string{
	0: "céu limpo", 1: "predominantemente limpo", 2: "parcialmente nublado", 3: "nublado",
	45: "neblina", 48: "neblina",
	51: "garoa", 53: "garoa", 55: "garoa", 56: "garoa", 57: "garoa",
	61: "chuva", 63: "chuva", 65: "chuva", 66: "chuva", 67: "chuva",
	71: "neve", 73: "neve", 75: "neve", 77: "neve",
	80: "pancadas de chuva", 81: "pancadas de chuva", 82: "pancadas de chuva",
	85: "pancadas de neve", 86: "pancadas de neve",
	95: "trovoada", 96: "trovoada com granizo", 99: "trovoada com granizo",
}

// Consultas agrupa os casos de uso de leitura.
type Consultas struct{ c *conector.Conectores }

// Nova cria o serviço.
func Nova(c *conector.Conectores) *Consultas { return &Consultas{c: c} }

// FonteIndisponivel converte uma falha de conector em 503.
func FonteIndisponivel(fonte string, err error) *erros.HTTP {
	motivo := "conexao"
	e := &erros.HTTP{Status: http.StatusServiceUnavailable, Codigo: "fonte_indisponivel"}
	if f := resiliencia.ComoFalha(err); f != nil {
		motivo = f.Motivo
		if f.Motivo == "circuito_aberto" {
			e.Headers = map[string]string{"Retry-After": strconv.Itoa(resiliencia.SegundosRetryAfter(f.Restante))}
		}
	}
	e.Mensagem = fmt.Sprintf("A fonte %s está indisponível (%s).", fonte, motivo)
	e.Extra = map[string]any{"fonte": fonte, "motivo": motivo}
	return e
}

func txt(s conector.Texto) *string {
	v := strings.TrimSpace(string(s))
	if v == "" {
		return nil
	}
	return &v
}

// ------------------------------------------------------------------ fontes de CEP

func deBrasilAPI(corpo []byte) (*Endereco, error) {
	var m conector.BrasilAPICEP
	if err := conector.Decodificar(corpo, &m); err != nil || m.CEP == "" {
		return nil, &resiliencia.Falha{Motivo: "resposta_invalida"}
	}
	cep := string(m.CEP)
	if n, ok := validacao.NormalizarCEP(cep); ok {
		cep = n
	}
	e := &Endereco{
		CEP: &cep, Logradouro: txt(m.Street), Bairro: txt(m.Neighborhood),
		Municipio: txt(m.City), UF: txt(m.State), Fonte: FonteBrasilAPICEP,
	}
	lat, okLat := conector.Coordenada(m.Location.Coordinates.Latitude)
	lon, okLon := conector.Coordenada(m.Location.Coordinates.Longitude)
	if okLat && okLon {
		e.Latitude, e.Longitude = &lat, &lon
	}
	return e, nil
}

func deViaCEP(corpo []byte, cepPedido string) (*Endereco, error) {
	var m conector.ViaCEP
	if err := conector.Decodificar(corpo, &m); err != nil {
		return nil, err
	}
	if m.Erro == true || m.Erro == "true" { // a ViaCEP devolve 200 + {"erro": "true"} para CEP inexistente
		return nil, nil
	}
	cep, ok := validacao.NormalizarCEP(string(m.CEP))
	if !ok {
		cep = cepPedido
	}
	return &Endereco{
		CEP: &cep, Logradouro: txt(m.Logradouro), Bairro: txt(m.Bairro),
		Municipio: txt(m.Localidade), UF: txt(m.UF), Fonte: FonteViaCEP,
	}, nil
}

func (s *Consultas) cepBrasilAPI(ctx context.Context, cep string, lerCache bool) (*Endereco, error) {
	r, err := s.c.BrasilAPI.GetJSON(ctx, "/cep/v2/"+cep, nil, lerCache)
	if err != nil {
		return nil, err
	}
	if r.Status != http.StatusOK {
		return nil, nil
	}
	return deBrasilAPI(r.Corpo)
}

func (s *Consultas) cepViaCEP(ctx context.Context, cep string, lerCache bool) (*Endereco, error) {
	r, err := s.c.ViaCEP.GetJSON(ctx, "/"+cep+"/json/", nil, lerCache)
	if err != nil {
		return nil, err
	}
	if r.Status != http.StatusOK {
		return nil, nil
	}
	return deViaCEP(r.Corpo, cep)
}

// cepEmCache evita disparar a corrida quando uma das fontes já está em cache.
func (s *Consultas) cepEmCache(cep string) *Endereco {
	if r, ok := s.c.BrasilAPI.EmCache("/cep/v2/"+cep, nil); ok {
		if e, err := deBrasilAPI(r.Corpo); err == nil {
			return e
		}
	}
	if r, ok := s.c.ViaCEP.EmCache("/"+cep+"/json/", nil); ok {
		if e, err := deViaCEP(r.Corpo, cep); err == nil && e != nil {
			return e
		}
	}
	return nil
}

type resultadoFonte struct {
	fonte    string
	endereco *Endereco
	err      error
}

type corrida struct {
	fonte         string
	endereco      *Endereco
	erros         map[string]string
	naoEncontrado map[string]bool
}

// primeiroSucesso lê até n resultados e para no primeiro endereço válido.
// Falhas e "não encontrado" só tiram a fonte da disputa.
func primeiroSucesso(resultados <-chan resultadoFonte, n int) corrida {
	c := corrida{erros: map[string]string{}, naoEncontrado: map[string]bool{}}
	for i := 0; i < n; i++ {
		r := <-resultados
		switch {
		case r.err != nil:
			if f := resiliencia.ComoFalha(r.err); f != nil {
				c.erros[r.fonte] = f.Motivo
			} else {
				c.erros[r.fonte] = "conexao"
			}
		case r.endereco == nil:
			c.naoEncontrado[r.fonte] = true
		default:
			c.fonte, c.endereco = r.fonte, r.endereco
			return c
		}
	}
	return c
}

// ------------------------------------------------------------------ /cep/{cep}

// CEP consulta as duas fontes em paralelo e devolve a primeira que responder.
func (s *Consultas) CEP(ctx context.Context, valor string, lerCache bool) (*Endereco, error) {
	cep, ok := validacao.NormalizarCEP(valor)
	if !ok {
		return nil, erros.Novo(http.StatusBadRequest, "cep_invalido", "CEP deve ter 8 dígitos.")
	}
	if lerCache {
		if e := s.cepEmCache(cep); e != nil {
			return e, nil
		}
	}

	ctxCorrida, cancelar := context.WithCancel(ctx)
	resultados := make(chan resultadoFonte, 2) // buffer: o perdedor nunca bloqueia
	var g errgroup.Group
	g.Go(func() error {
		e, err := s.cepBrasilAPI(ctxCorrida, cep, lerCache)
		resultados <- resultadoFonte{FonteBrasilAPICEP, e, err}
		return nil
	})
	g.Go(func() error {
		e, err := s.cepViaCEP(ctxCorrida, cep, lerCache)
		resultados <- resultadoFonte{FonteViaCEP, e, err}
		return nil
	})
	c := primeiroSucesso(resultados, 2)
	cancelar() // o perdedor é cancelado
	_ = g.Wait()

	if c.endereco != nil {
		return c.endereco, nil
	}
	if len(c.naoEncontrado) > 0 {
		return nil, erros.Novo(http.StatusNotFound, "cep_nao_encontrado", fmt.Sprintf("CEP %s não encontrado.", cep))
	}
	fonte := FonteViaCEP
	if _, ok := c.erros[FonteBrasilAPICEP]; ok {
		fonte = FonteBrasilAPICEP
	}
	return nil, &erros.HTTP{
		Status: http.StatusServiceUnavailable, Codigo: "fonte_indisponivel",
		Mensagem: "Nenhuma fonte de CEP respondeu.",
		Extra:    map[string]any{"fonte": fonte, "motivo": c.erros[fonte]},
	}
}

// ------------------------------------------------------------------ /feriados/{ano}

// Feriados lista os feriados nacionais do ano.
func (s *Consultas) Feriados(ctx context.Context, valor string, lerCache bool) (*Feriados, error) {
	ano, ok := validacao.ValidarAno(valor)
	if !ok {
		return nil, erros.Novo(http.StatusBadRequest, "ano_invalido", "Ano deve estar entre 1900 e 2199.")
	}
	r, err := s.c.BrasilAPI.GetJSON(ctx, fmt.Sprintf("/feriados/v1/%d", ano), nil, lerCache)
	if err != nil {
		return nil, FonteIndisponivel(fonteFeriados, err)
	}
	var itens []map[string]any
	if r.Status != http.StatusOK || json.Unmarshal(r.Corpo, &itens) != nil {
		return nil, erros.Novo(http.StatusNotFound, "nao_encontrado", fmt.Sprintf("Sem feriados para %d.", ano))
	}
	out := &Feriados{Ano: ano, Feriados: make([]Feriado, 0, len(itens)), Fonte: "brasilapi"}
	for _, item := range itens {
		if item == nil {
			continue
		}
		tipo := "national"
		if t, ok := item["type"]; ok {
			tipo = fmt.Sprint(t)
		}
		out.Feriados = append(out.Feriados, Feriado{Data: fmt.Sprint(item["date"]), Nome: fmt.Sprint(item["name"]), Tipo: tipo})
	}
	return out, nil
}

// ------------------------------------------------------------------ clima

func fmtCoord(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func (s *Consultas) clima(ctx context.Context, lat, lon float64, lerCache bool) (*Clima, error) {
	params := url.Values{}
	params.Set("latitude", fmtCoord(lat))
	params.Set("longitude", fmtCoord(lon))
	params.Set("current", parametrosClimaCur)
	params.Set("timezone", "America/Sao_Paulo")
	r, err := s.c.OpenMeteo.GetJSON(ctx, "/forecast", params, lerCache)
	if err != nil {
		return nil, err
	}
	var m conector.OpenMeteo
	if r.Status != http.StatusOK || conector.Decodificar(r.Corpo, &m) != nil || m.Current == nil ||
		m.Current.Temperature2m == nil || m.Current.WindSpeed10m == nil || m.Current.WeatherCode == nil || m.Current.Time == "" {
		return nil, &resiliencia.Falha{Motivo: "resposta_invalida"}
	}
	codigo := int(*m.Current.WeatherCode)
	descricao, ok := descricoesWMO[codigo]
	if !ok {
		descricao = "desconhecido"
	}
	return &Clima{
		TemperaturaC: *m.Current.Temperature2m, VentoKmh: *m.Current.WindSpeed10m, CodigoTempo: codigo,
		Descricao: descricao, Horario: m.Current.Time, Fonte: FonteClima,
	}, nil
}

// ------------------------------------------------------------------ /empresas/{cnpj}

// Empresa agrega CNPJ, endereço (com fallback) e clima, com degradação graciosa.
func (s *Consultas) Empresa(ctx context.Context, valor string, lerCache bool) (*Empresa, error) {
	cnpj, ok := validacao.NormalizarCNPJ(valor)
	if !ok {
		return nil, erros.Novo(http.StatusBadRequest, "cnpj_invalido", "CNPJ inválido (formato ou dígitos verificadores).")
	}
	r, err := s.c.BrasilAPI.GetJSON(ctx, "/cnpj/v1/"+cnpj, nil, lerCache)
	if err != nil {
		return nil, FonteIndisponivel(FonteCNPJ, err)
	}
	if r.Status == http.StatusNotFound {
		return nil, erros.Novo(http.StatusNotFound, "cnpj_nao_encontrado", fmt.Sprintf("CNPJ %s não encontrado.", cnpj))
	}
	var dados conector.BrasilAPICNPJ
	if conector.Decodificar(r.Corpo, &dados) != nil || dados.CNPJ == "" || dados.RazaoSocial == "" {
		return nil, FonteIndisponivel(FonteCNPJ, &resiliencia.Falha{Motivo: "resposta_invalida"})
	}

	var partes []string
	for _, p := range []conector.Texto{dados.DescricaoTipoLogradouro, dados.Logradouro} {
		if p != "" {
			partes = append(partes, string(p))
		}
	}
	enderecoCNPJ := Endereco{
		Logradouro: txt(conector.Texto(strings.Join(partes, " "))),
		Bairro:     txt(dados.Bairro), Municipio: txt(dados.Municipio), UF: txt(dados.UF),
		Fonte: FonteCNPJ,
	}
	if cep, ok := validacao.NormalizarCEP(string(dados.CEP)); ok {
		enderecoCNPJ.CEP = &cep
	}

	empresa := &Empresa{
		CNPJ:         cnpj,
		RazaoSocial:  string(dados.RazaoSocial),
		NomeFantasia: txt(dados.NomeFantasia),
		Situacao:     "DESCONHECIDA",
		Fontes:       []string{FonteCNPJ},
		Erros:        []ErroFonte{},
	}
	if situacao := txt(dados.DescricaoSituacao); situacao != nil {
		empresa.Situacao = *situacao
	}
	endereco := enderecoCNPJ
	if enderecoCNPJ.CEP != nil {
		endereco, empresa.Clima = s.enderecoEClima(ctx, *enderecoCNPJ.CEP, lerCache, enderecoCNPJ, empresa)
	}
	empresa.Endereco = EnderecoEmpresa{Endereco: endereco, Numero: txt(dados.Numero), Complemento: txt(dados.Complemento)}
	empresa.Parcial = len(empresa.Erros) > 0
	return empresa, nil
}

func (s *Consultas) enderecoEClima(ctx context.Context, cep string, lerCache bool, enderecoCNPJ Endereco, empresa *Empresa) (Endereco, *Clima) {
	resultados := make(chan resultadoFonte, 2)
	ctxViaCEP, cancelarViaCEP := context.WithCancel(ctx)
	defer cancelarViaCEP()

	var (
		g             errgroup.Group
		brasilapi     *Endereco
		errBrasilAPI  error
		clima         *Clima
		errClima      error
		disputantes   = 1
		brasilEmCache = false
	)
	if lerCache {
		_, brasilEmCache = s.c.BrasilAPI.EmCache("/cep/v2/"+cep, nil)
	}

	// BrasilAPI CEP -> (coordenadas) -> Open-Meteo, em sequência, numa goroutine só.
	g.Go(func() error {
		brasilapi, errBrasilAPI = s.cepBrasilAPI(ctx, cep, lerCache)
		resultados <- resultadoFonte{FonteBrasilAPICEP, brasilapi, errBrasilAPI}
		if errBrasilAPI == nil && brasilapi != nil && brasilapi.Latitude != nil {
			clima, errClima = s.clima(ctx, *brasilapi.Latitude, *brasilapi.Longitude, lerCache)
		}
		return nil
	})
	// Com a BrasilAPI em cache a corrida já está decidida; não gasta chamada na ViaCEP.
	if !brasilEmCache {
		disputantes = 2
		g.Go(func() error {
			e, err := s.cepViaCEP(ctxViaCEP, cep, lerCache)
			resultados <- resultadoFonte{FonteViaCEP, e, err}
			return nil
		})
	}

	c := primeiroSucesso(resultados, disputantes)
	if c.fonte == FonteBrasilAPICEP {
		cancelarViaCEP() // perdeu a corrida
	}
	_ = g.Wait() // garante que a BrasilAPI (e o clima) terminaram

	endereco := enderecoCNPJ
	if c.endereco != nil {
		endereco = *c.endereco
		empresa.Fontes = append(empresa.Fontes, c.fonte)
		if c.fonte == FonteViaCEP && brasilapi != nil && brasilapi.Latitude != nil {
			endereco.Latitude, endereco.Longitude = brasilapi.Latitude, brasilapi.Longitude
			empresa.Fontes = append(empresa.Fontes, FonteBrasilAPICEP)
		}
	}
	if errBrasilAPI != nil {
		empresa.Erros = append(empresa.Erros, ErroFonte{FonteBrasilAPICEP, motivo(errBrasilAPI)})
	}
	if c.endereco == nil {
		if m, ok := c.erros[FonteViaCEP]; ok {
			empresa.Erros = append(empresa.Erros, ErroFonte{FonteViaCEP, m})
		}
	}
	if clima != nil {
		empresa.Fontes = append(empresa.Fontes, FonteClima)
	}
	if errClima != nil {
		empresa.Erros = append(empresa.Erros, ErroFonte{FonteClima, motivo(errClima)})
	}
	return endereco, clima
}

func motivo(err error) string {
	if f := resiliencia.ComoFalha(err); f != nil {
		return f.Motivo
	}
	return "conexao"
}
