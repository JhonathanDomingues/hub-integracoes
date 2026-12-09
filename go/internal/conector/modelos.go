package conector

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"

	"hub-integracoes/internal/resiliencia"
)

// Texto aceita string, número ou null no JSON (a BrasilAPI às vezes manda número).
type Texto string

// UnmarshalJSON implementa json.Unmarshaler.
func (t *Texto) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*t = ""
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = Texto(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*t = Texto(n.String())
	return nil
}

// BrasilAPICNPJ é o subconjunto usado da resposta /cnpj/v1.
type BrasilAPICNPJ struct {
	CNPJ                    Texto `json:"cnpj"`
	RazaoSocial             Texto `json:"razao_social"`
	NomeFantasia            Texto `json:"nome_fantasia"`
	DescricaoSituacao       Texto `json:"descricao_situacao_cadastral"`
	DescricaoTipoLogradouro Texto `json:"descricao_tipo_de_logradouro"`
	Logradouro              Texto `json:"logradouro"`
	Numero                  Texto `json:"numero"`
	Complemento             Texto `json:"complemento"`
	Bairro                  Texto `json:"bairro"`
	CEP                     Texto `json:"cep"`
	Municipio               Texto `json:"municipio"`
	UF                      Texto `json:"uf"`
}

// BrasilAPICEP é a resposta /cep/v2.
type BrasilAPICEP struct {
	CEP          Texto `json:"cep"`
	State        Texto `json:"state"`
	City         Texto `json:"city"`
	Neighborhood Texto `json:"neighborhood"`
	Street       Texto `json:"street"`
	Location     struct {
		Coordinates struct {
			Latitude  any `json:"latitude"`
			Longitude any `json:"longitude"`
		} `json:"coordinates"`
	} `json:"location"`
}

// ViaCEP é a resposta da ViaCEP ({"erro": "true"} para CEP inexistente).
type ViaCEP struct {
	CEP        Texto `json:"cep"`
	Logradouro Texto `json:"logradouro"`
	Bairro     Texto `json:"bairro"`
	Localidade Texto `json:"localidade"`
	UF         Texto `json:"uf"`
	Erro       any   `json:"erro"`
}

// OpenMeteo é o subconjunto usado de /forecast.
type OpenMeteo struct {
	Current *struct {
		Time          string   `json:"time"`
		Temperature2m *float64 `json:"temperature_2m"`
		WindSpeed10m  *float64 `json:"wind_speed_10m"`
		WeatherCode   *float64 `json:"weather_code"`
	} `json:"current"`
}

// Decodificar converte o corpo no modelo; erro vira falha "resposta_invalida".
func Decodificar(corpo []byte, destino any) error {
	if err := json.Unmarshal(corpo, destino); err != nil {
		return &resiliencia.Falha{Motivo: "resposta_invalida"}
	}
	return nil
}

// Coordenada aceita número ou string numérica.
func Coordenada(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}
