// Pacote validacao normaliza e valida CNPJ (numérico e alfanumérico), CEP e ano.
//
// O CNPJ alfanumérico (IN RFB 2.229/2024) usa o mesmo cálculo de dígitos
// verificadores: cada caractere vale (código ASCII - 48), e os dois dígitos
// verificadores continuam numéricos.
package validacao

import (
	"strconv"
	"strings"
)

var (
	pesosDV1 = []int{5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
	pesosDV2 = []int{6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
)

func digito(base string, pesos []int) byte {
	soma := 0
	for i := 0; i < len(base); i++ {
		soma += int(base[i]-'0') * pesos[i]
	}
	resto := soma % 11
	if resto < 2 {
		return '0'
	}
	return byte('0' + 11 - resto)
}

// NormalizarCNPJ devolve o CNPJ em 14 caracteres maiúsculos e true, ou "" e false.
func NormalizarCNPJ(valor string) (string, bool) {
	var b strings.Builder
	for _, r := range valor {
		switch {
		case r == '.' || r == '-' || r == '/' || r == ' ' || r == '\t':
			continue
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		default:
			b.WriteRune(r)
		}
	}
	cnpj := b.String()
	if len(cnpj) != 14 {
		return "", false
	}
	for i := 0; i < 14; i++ {
		c := cnpj[i]
		numero := c >= '0' && c <= '9'
		letra := c >= 'A' && c <= 'Z'
		if i < 12 && !numero && !letra || i >= 12 && !numero {
			return "", false
		}
	}
	if strings.Count(cnpj, cnpj[:1]) == 14 { // todos iguais: passa no cálculo, mas é inválido
		return "", false
	}
	dv1 := digito(cnpj[:12], pesosDV1)
	dv2 := digito(cnpj[:12]+string(dv1), pesosDV2)
	if cnpj[12] != dv1 || cnpj[13] != dv2 {
		return "", false
	}
	return cnpj, true
}

// NormalizarCEP remove hífen e ponto e exige 8 dígitos ASCII.
func NormalizarCEP(valor string) (string, bool) {
	cep := strings.TrimSpace(strings.NewReplacer("-", "", ".", "").Replace(valor))
	if len(cep) != 8 {
		return "", false
	}
	for i := 0; i < 8; i++ {
		if cep[i] < '0' || cep[i] > '9' {
			return "", false
		}
	}
	return cep, true
}

// ValidarAno aceita 4 dígitos entre 1900 e 2199.
func ValidarAno(valor string) (int, bool) {
	if len(valor) != 4 {
		return 0, false
	}
	for i := 0; i < 4; i++ {
		if valor[i] < '0' || valor[i] > '9' {
			return 0, false
		}
	}
	ano, _ := strconv.Atoi(valor)
	return ano, ano >= 1900 && ano <= 2199
}
