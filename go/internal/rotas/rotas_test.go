package rotas

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func evento(t *testing.T) map[string]any {
	t.Helper()
	bruto := `{"event":"run.finished","run":{"id":"run-1","robot_nome":"Coletor Diário","status":"SUCCESS",
		"items_collected":42,"started_at":"2026-12-09T08:00:00-03:00","finished_at":"2026-12-09T08:05:30.123Z","error":null}}`
	dec := json.NewDecoder(strings.NewReader(bruto))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func comoJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTemplateDoPainelDeRobos(t *testing.T) {
	saida, err := Mapear(evento(t), []Regra{NovaRegra("text", map[string]any{
		"template": "Robô {run.robot_nome} terminou com status {run.status} ({run.items_collected} itens)",
	})})
	if err != nil {
		t.Fatal(err)
	}
	if saida["text"] != "Robô Coletor Diário terminou com status SUCCESS (42 itens)" {
		t.Fatalf("text = %q", saida["text"])
	}
}

func TestDotPathTransformacoesEPadrao(t *testing.T) {
	saida, err := Mapear(evento(t), []Regra{
		NovaRegra("tipo", map[string]any{"valor": "execucao_robo"}),
		NovaRegra("execucao.robo", map[string]any{"de": "run.robot_nome", "transformar": "upper"}),
		NovaRegra("execucao.status", map[string]any{"de": "run.status", "transformar": "lower"}),
		NovaRegra("execucao.fim", map[string]any{"de": "run.finished_at", "transformar": "data", "formato": "%d/%m/%Y %H:%M:%S"}),
		NovaRegra("execucao.erro", map[string]any{"de": "run.error", "padrao": "sem erro"}),
		NovaRegra("execucao.itens", map[string]any{"de": "run.items_collected"}),
		NovaRegra("execucao.x", map[string]any{"de": "run.inexistente"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	quer := `{"execucao":{"erro":"sem erro","fim":"09/12/2026 08:05:30","itens":42,"robo":"COLETOR DIÁRIO","status":"success","x":null},"tipo":"execucao_robo"}`
	if got := comoJSON(t, saida); got != quer {
		t.Fatalf("saida =\n%s\nquer\n%s", got, quer)
	}
}

func TestTemplateCampoAusenteEListas(t *testing.T) {
	saida, _ := Mapear(map[string]any{"a": 1.0}, []Regra{NovaRegra("t", map[string]any{"template": "[{b.c}]"})})
	if saida["t"] != "[]" {
		t.Fatalf("t = %q", saida["t"])
	}
	m := map[string]any{"itens": []any{map[string]any{"id": 7.0}}}
	saida, _ = Mapear(m, []Regra{NovaRegra("primeiro", map[string]any{"de": "itens.0.id"})})
	if saida["primeiro"] != 7.0 {
		t.Fatalf("primeiro = %v", saida["primeiro"])
	}
}

func TestComoTexto(t *testing.T) {
	casos := []struct {
		v    any
		quer string
	}{
		{nil, ""}, {true, "true"}, {false, "false"}, {42.0, "42"}, {1.5, "1.5"},
		{json.Number("42"), "42"}, {json.Number("42.0"), "42"}, {json.Number("12345678901234567890"), "12345678901234567890"},
		{"x", "x"}, {map[string]any{"b": 1.0, "a": []any{1.0, "é"}}, `{"a":[1,"é"],"b":1}`},
	}
	for _, c := range casos {
		if got := ComoTexto(c.v); got != c.quer {
			t.Errorf("ComoTexto(%#v) = %q; quer %q", c.v, got, c.quer)
		}
	}
}

func TestFormatarData(t *testing.T) {
	casos := [][3]string{
		{"2026-12-09", "%d/%m/%Y", "09/12/2026"},
		{"2026-12-09T08:05:30-03:00", "%H:%M", "08:05"}, // mantém o fuso original
		{"2026-12-09T23:59:59.999999999Z", "%Y%m%d %H%M%S %%", "20261209 235959 %"},
	}
	for _, c := range casos {
		got, err := FormatarData(c[0], c[1])
		if err != nil || got != c[2] {
			t.Errorf("FormatarData(%q, %q) = %q, %v", c[0], c[1], got, err)
		}
	}
	for _, ruim := range []any{"09/12/2026", "2026-02-30", "2026-12-09T25:00:00Z", "2026-12-09 08:00:00", 20261209.0, "2026-12-09T08:00:00+99:00"} {
		_, err := FormatarData(ruim, "%Y")
		var em *ErroMapeamento
		if !errors.As(err, &em) {
			t.Errorf("FormatarData(%#v) deveria falhar", ruim)
		}
	}
	if _, err := FormatarData("ontem", "%Y"); err.Error() != "data inválida: 'ontem'" {
		t.Errorf("mensagem = %q", err)
	}
}

func TestRegrasInvalidas(t *testing.T) {
	ruins := []Regra{
		NovaRegra("x", map[string]any{}),
		NovaRegra("x", map[string]any{"de": "a", "valor": 1}),
		NovaRegra("x", map[string]any{"de": "a", "transformar": "data", "formato": "%Q"}),
		NovaRegra("x", map[string]any{"de": "a", "transformar": "reverse"}),
	}
	for i, r := range ruins {
		if r.Validar() == nil {
			t.Errorf("regra %d deveria ser inválida", i)
		}
	}
	if _, err := Mapear(map[string]any{}, []Regra{
		NovaRegra("x", map[string]any{"valor": 1}), NovaRegra("x.y", map[string]any{"valor": 2}),
	}); err == nil {
		t.Error("conflito de caminho deveria falhar")
	}
}

func TestExpandirAmbiente(t *testing.T) {
	t.Setenv("HUB_X", "http://x")
	t.Setenv("HUB_Y", "")
	if got := ExpandirAmbiente("${HUB_X}/a ${HUB_Y:-padrao} [${HUB_Y}]"); got != "http://x/a padrao []" {
		t.Fatalf("got %q", got)
	}
}

func TestCarregaORoutesYamlDoContrato(t *testing.T) {
	t.Setenv("NOTIFY_WEBHOOK_URL", "http://chat.test/hook")
	cfg, err := Carregar(filepath.Join("..", "..", "..", "contract", "routes.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Destinos["chat-notificacoes"].URL != "http://chat.test/hook" {
		t.Fatalf("url = %q", cfg.Destinos["chat-notificacoes"].URL)
	}
	nomes := func(rs []Rota) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Nome)
		}
		return out
	}
	ev := evento(t)
	if got := nomes(cfg.RotasPara("painel-robos", "run.finished", ev)); !reflect.DeepEqual(got, []string{"robos-fim-execucao-chat", "robos-fim-execucao-auditoria"}) {
		t.Fatalf("rotas = %v", got)
	}
	ev["run"].(map[string]any)["status"] = "failed"
	if got := nomes(cfg.RotasPara("painel-robos", "run.finished", ev)); len(got) != 3 || got[2] != "robos-falha-alerta" {
		t.Fatalf("rotas = %v", got)
	}
	if len(cfg.RotasPara("painel-robos", "run.started", ev)) != 0 {
		t.Fatal("run.started não tem rota")
	}
}

func TestReferenciaQuebradaECampoDesconhecido(t *testing.T) {
	dir := t.TempDir()
	arquivo := filepath.Join(dir, "routes.yaml")
	_ = os.WriteFile(arquivo, []byte("versao: 1\norigens: {a: {}}\ndestinos: {}\n"+
		"rotas: [{nome: r, origem: a, evento: e, destinos: [nao-existe], mapeamento: [{para: x, valor: 1}]}]\n"), 0o600)
	if _, err := Carregar(arquivo); err == nil || !strings.Contains(err.Error(), "destino desconhecido") {
		t.Fatalf("err = %v", err)
	}
	_ = os.WriteFile(arquivo, []byte("versao: 1\norigens: {}\ndestinos: {}\nrotas: []\nextra: 1\n"), 0o600)
	if _, err := Carregar(arquivo); err == nil {
		t.Fatal("campo desconhecido deveria falhar")
	}
}

func TestAssinaturaHMAC(t *testing.T) {
	corpo := []byte(`{"event":"run.finished"}`)
	mac := hmac.New(sha256.New, []byte("segredo"))
	mac.Write(corpo)
	assinatura := hex.EncodeToString(mac.Sum(nil))
	if !AssinaturaValida(corpo, "segredo", assinatura) || !AssinaturaValida(corpo, "segredo", "sha256="+strings.ToUpper(assinatura)) {
		t.Fatal("assinatura correta recusada")
	}
	if AssinaturaValida(corpo, "outro", assinatura) || AssinaturaValida(append(bytes.Clone(corpo), ' '), "segredo", assinatura) || AssinaturaValida(corpo, "segredo", "") {
		t.Fatal("assinatura errada aceita")
	}
}
