package validacao

import "testing"

func TestCNPJValido(t *testing.T) {
	casos := map[string]string{
		"12345678000195":     "12345678000195",
		"12.345.678/0001-95": "12345678000195",
		"11.222.333/0001-81": "11222333000181",
		"12.ABC.345/01DE-35": "12ABC34501DE35", // exemplo oficial de CNPJ alfanumérico
		"12abc34501de35":     "12ABC34501DE35",
	}
	for entrada, esperado := range casos {
		got, ok := NormalizarCNPJ(entrada)
		if !ok || got != esperado {
			t.Errorf("NormalizarCNPJ(%q) = %q, %v; quer %q", entrada, got, ok, esperado)
		}
	}
}

func TestCNPJInvalido(t *testing.T) {
	for _, entrada := range []string{
		"12345678000194", "12345678000159", "00000000000000", "11111111111111",
		"1234567800019", "123456780001955", "12ABC34501DE3X", "12ABC34501DE36", "", "abc",
		"1234567800019é",
	} {
		if got, ok := NormalizarCNPJ(entrada); ok {
			t.Errorf("NormalizarCNPJ(%q) aceitou: %q", entrada, got)
		}
	}
}

func TestCEPEAno(t *testing.T) {
	if cep, ok := NormalizarCEP("01310-100"); !ok || cep != "01310100" {
		t.Fatalf("cep = %q, %v", cep, ok)
	}
	for _, ruim := range []string{"0131010", "abcdefgh", "０１３１０１００"} {
		if _, ok := NormalizarCEP(ruim); ok {
			t.Errorf("CEP %q aceito", ruim)
		}
	}
	for entrada, valido := range map[string]bool{"2026": true, "1900": true, "2199": true, "1899": false, "2200": false, "20a6": false, "026": false} {
		if _, ok := ValidarAno(entrada); ok != valido {
			t.Errorf("ValidarAno(%q) = %v", entrada, ok)
		}
	}
}
