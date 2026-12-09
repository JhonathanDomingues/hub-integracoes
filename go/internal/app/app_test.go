package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"hub-integracoes/internal/config"
	"hub-integracoes/internal/logs"
)

const (
	segredo = "segredo-de-teste"
	cnpj    = "12345678000195"
)

// externo simula BrasilAPI, ViaCEP, Open-Meteo e os webhooks num só httptest.Server.
type externo struct {
	mu        sync.Mutex
	srv       *httptest.Server
	status    map[string][]int // serviço -> fila de status a devolver (o último se repete)
	atraso    map[string]time.Duration
	chamadas  map[string]int
	recebidos map[string][]map[string]any
	headers   map[string][]http.Header
}

func novoExterno(t *testing.T) *externo {
	e := &externo{
		status: map[string][]int{}, atraso: map[string]time.Duration{}, chamadas: map[string]int{},
		recebidos: map[string][]map[string]any{}, headers: map[string][]http.Header{},
	}
	e.srv = httptest.NewServer(http.HandlerFunc(e.servir))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *externo) definir(servico string, status ...int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status[servico] = status
}

func (e *externo) n(servico string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.chamadas[servico]
}

func servicoDe(r *http.Request) string {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/brasilapi/cnpj/"):
		return "cnpj"
	case strings.HasPrefix(p, "/brasilapi/cep/"):
		return "cep"
	case strings.HasPrefix(p, "/brasilapi/feriados/"):
		return "feriados"
	case strings.HasPrefix(p, "/viacep/"):
		return "viacep"
	case strings.HasPrefix(p, "/meteo/"):
		return "clima"
	case strings.HasPrefix(p, "/hook/"):
		return strings.TrimPrefix(p, "/hook/")
	}
	return "?"
}

func (e *externo) servir(w http.ResponseWriter, r *http.Request) {
	s := servicoDe(r)
	e.mu.Lock()
	e.chamadas[s]++
	status := http.StatusOK
	if fila := e.status[s]; len(fila) > 0 {
		status = fila[0]
		if len(fila) > 1 {
			e.status[s] = fila[1:]
		}
	}
	atraso := e.atraso[s]
	e.mu.Unlock()

	if atraso > 0 {
		select {
		case <-time.After(atraso):
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if status != http.StatusOK {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"erro":"simulado"}`)
		return
	}
	switch s {
	case "cnpj":
		if !strings.HasSuffix(r.URL.Path, cnpj) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"não encontrado"}`)
			return
		}
		_, _ = io.WriteString(w, `{"cnpj":"12345678000195","razao_social":"ROBOTICA EXEMPLO LTDA","nome_fantasia":"ROBOEX",
			"descricao_situacao_cadastral":"ATIVA","descricao_tipo_de_logradouro":"AVENIDA","logradouro":"PAULISTA",
			"numero":1000,"complemento":"","bairro":"BELA VISTA","cep":"01310100","municipio":"SAO PAULO","uf":"SP"}`)
	case "cep":
		_, _ = io.WriteString(w, `{"cep":"01310100","state":"SP","city":"São Paulo","neighborhood":"Bela Vista",
			"street":"Avenida Paulista","location":{"type":"Point","coordinates":{"longitude":"-46.6565","latitude":"-23.5613"}}}`)
	case "viacep":
		_, _ = io.WriteString(w, `{"cep":"01310-100","logradouro":"Avenida Paulista","bairro":"Bela Vista","localidade":"São Paulo","uf":"SP"}`)
	case "clima":
		_, _ = io.WriteString(w, `{"current":{"time":"2026-12-09T15:00","temperature_2m":27.5,"wind_speed_10m":11,"weather_code":3}}`)
	case "feriados":
		_, _ = io.WriteString(w, `[{"date":"2026-12-25","name":"Natal","type":"national"}]`)
	default: // webhooks
		var corpo map[string]any
		_ = json.NewDecoder(r.Body).Decode(&corpo)
		e.mu.Lock()
		e.recebidos[s] = append(e.recebidos[s], corpo)
		e.headers[s] = append(e.headers[s], r.Header.Clone())
		e.mu.Unlock()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
}

type hub struct {
	*httptest.Server
	ext *externo
}

func novoHub(t *testing.T) *hub {
	t.Helper()
	ext := novoExterno(t)
	t.Setenv("PAINEL_WEBHOOK_SECRET", segredo)
	t.Setenv("NOTIFY_WEBHOOK_URL", ext.srv.URL+"/hook/chat")
	t.Setenv("AUDITORIA_WEBHOOK_URL", ext.srv.URL+"/hook/auditoria")
	cfg := config.Padrao()
	cfg.BrasilAPIURL = ext.srv.URL + "/brasilapi"
	cfg.ViaCEPURL = ext.srv.URL + "/viacep"
	cfg.OpenMeteoURL = ext.srv.URL + "/meteo"
	cfg.Timeout = 300 * time.Millisecond
	cfg.RetryBase = time.Millisecond
	cfg.RetryMax = 5 * time.Millisecond
	cfg.BreakerCooldown = time.Minute
	cfg.ContractDir = filepath.Join("..", "..", "..", "contract")
	cfg.RoutesFile = filepath.Join(cfg.ContractDir, "routes.yaml")

	srv, fechar, err := Montar(context.Background(), cfg, logs.Descartar(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fechar)
	h := &hub{Server: httptest.NewServer(srv.Handler()), ext: ext}
	t.Cleanup(h.Close)
	return h
}

type resposta struct {
	status  int
	headers http.Header
	corpo   []byte
}

func (r resposta) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.corpo, &m); err != nil {
		t.Fatalf("json inválido (%d): %s", r.status, r.corpo)
	}
	return m
}

func (h *hub) fazer(t *testing.T, metodo, caminho string, corpo []byte, headers map[string]string) resposta {
	t.Helper()
	req, _ := http.NewRequest(metodo, h.URL+caminho, strings.NewReader(string(corpo)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resposta{resp.StatusCode, resp.Header, b}
}

func (h *hub) get(t *testing.T, caminho string, semCache bool) resposta {
	headers := map[string]string{}
	if semCache {
		headers["Cache-Control"] = "no-cache"
	}
	return h.fazer(t, http.MethodGet, caminho, nil, headers)
}

func assinar(corpo []byte) string {
	mac := hmac.New(sha256.New, []byte(segredo))
	mac.Write(corpo)
	return hex.EncodeToString(mac.Sum(nil))
}

// eventoRun segue o formato real do painel-robos (painel-robos/server/src/webhook.ts).
func eventoRun(status string) []byte {
	erro := "null"
	if status == "failed" {
		erro = `"captcha"`
	}
	return []byte(fmt.Sprintf(`{"event":"run.finished","delivery_id":"entrega-1","sent_at":"2026-12-09T11:05:31.002Z",
		"run":{"id":"run-1","robot_id":"rb-coletor","robot_nome":"Coletor Diário","status":%q,"trigger":"schedule",
		"params":{},"attempts":1,"items_collected":42,"error":%s,"created_at":"2026-12-09T10:59:59.000Z",
		"started_at":"2026-12-09T11:00:00.000Z","finished_at":"2026-12-09T11:05:30.000Z","duration_ms":330000,
		"logs_tail":["ok"]}}`, status, erro))
}

func (h *hub) enviar(t *testing.T, corpo []byte, chave string) resposta {
	headers := map[string]string{"Content-Type": "application/json", "X-Signature": assinar(corpo)}
	if chave != "" {
		headers["Idempotency-Key"] = chave
	}
	return h.fazer(t, http.MethodPost, "/eventos/painel-robos", corpo, headers)
}

func estados(t *testing.T, h *hub) map[string]string {
	out := map[string]string{}
	for _, c := range h.get(t, "/status/conectores", false).json(t)["conectores"].([]any) {
		m := c.(map[string]any)
		out[m["nome"].(string)] = m["estado"].(string)
	}
	return out
}

// ------------------------------------------------------------------ consultas

func TestEmpresaAgregaAsTresFontes(t *testing.T) {
	h := novoHub(t)
	r := h.get(t, "/empresas/12.345.6780001-95", false)
	if r.status != 200 {
		t.Fatalf("status %d: %s", r.status, r.corpo)
	}
	c := r.json(t)
	end := c["endereco"].(map[string]any)
	if c["cnpj"] != cnpj || end["numero"] != "1000" || end["complemento"] != nil || end["latitude"] != -23.5613 {
		t.Fatalf("corpo: %s", r.corpo)
	}
	if c["clima"].(map[string]any)["descricao"] != "nublado" || c["parcial"] != false || len(c["erros"].([]any)) != 0 {
		t.Fatalf("corpo: %s", r.corpo)
	}
}

func TestCNPJInvalidoNaoChamaNinguem(t *testing.T) {
	h := novoHub(t)
	for _, v := range []string{"12345678000194", "00000000000000", "123"} {
		if r := h.get(t, "/empresas/"+v, false); r.status != 400 || r.json(t)["erro"] != "cnpj_invalido" {
			t.Fatalf("%s: %d %s", v, r.status, r.corpo)
		}
	}
	if h.ext.n("cnpj") != 0 {
		t.Fatal("não deveria chamar a BrasilAPI")
	}
	if r := h.get(t, "/empresas/11222333000181", false); r.status != 404 || r.json(t)["erro"] != "cnpj_nao_encontrado" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
}

func TestFallbackParaViaCEP(t *testing.T) {
	h := novoHub(t)
	h.ext.definir("cep", 500)
	c := h.get(t, "/empresas/"+cnpj, true).json(t)
	if c["endereco"].(map[string]any)["fonte"] != "viacep" || c["clima"] != nil || c["parcial"] != true {
		t.Fatalf("%v", c)
	}
	if !reflect.DeepEqual(c["erros"], []any{map[string]any{"fonte": "brasilapi:cep", "motivo": "http_500"}}) {
		t.Fatalf("erros = %v", c["erros"])
	}
	if h.ext.n("cep") != 3 {
		t.Fatalf("retry: %d chamadas", h.ext.n("cep"))
	}
}

func TestPrimeiroQueRespondeVence(t *testing.T) {
	h := novoHub(t)
	h.ext.mu.Lock()
	h.ext.atraso["cep"] = 150 * time.Millisecond
	h.ext.mu.Unlock()
	c := h.get(t, "/empresas/"+cnpj, true).json(t)
	if c["endereco"].(map[string]any)["fonte"] != "viacep" || c["clima"] == nil {
		t.Fatalf("%v", c)
	}
	quer := []any{"brasilapi:cnpj", "viacep", "brasilapi:cep", "open-meteo"}
	if !reflect.DeepEqual(c["fontes"], quer) {
		t.Fatalf("fontes = %v", c["fontes"])
	}
}

func TestAmbasFontesDeCEPFalham(t *testing.T) {
	h := novoHub(t)
	h.ext.definir("cep", 500)
	h.ext.definir("viacep", 503)
	c := h.get(t, "/empresas/"+cnpj, true).json(t)
	end := c["endereco"].(map[string]any)
	if end["fonte"] != "brasilapi:cnpj" || end["logradouro"] != "AVENIDA PAULISTA" || len(c["erros"].([]any)) != 2 {
		t.Fatalf("%v", c)
	}
}

func TestTimeoutNoClimaDegrada(t *testing.T) {
	h := novoHub(t)
	h.ext.mu.Lock()
	h.ext.atraso["clima"] = time.Second
	h.ext.mu.Unlock()
	c := h.get(t, "/empresas/"+cnpj, true).json(t)
	if c["clima"] != nil || !reflect.DeepEqual(c["erros"], []any{map[string]any{"fonte": "open-meteo", "motivo": "timeout"}}) {
		t.Fatalf("%v", c)
	}
}

func TestBreakerAbreEFalhaRapido(t *testing.T) {
	h := novoHub(t)
	h.ext.definir("cnpj", 502)
	r := h.get(t, "/empresas/"+cnpj, true)
	if r.status != 503 || r.json(t)["motivo"] != "http_502" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	h.get(t, "/empresas/"+cnpj, true) // 6 falhas >= limite 5
	if estados(t, h)["brasilapi"] != "open" {
		t.Fatal("breaker deveria abrir")
	}
	antes := h.ext.n("cnpj")
	r = h.get(t, "/empresas/"+cnpj, true)
	if r.json(t)["motivo"] != "circuito_aberto" || r.headers.Get("Retry-After") == "" || h.ext.n("cnpj") != antes {
		t.Fatalf("%s %v", r.corpo, r.headers)
	}
	if !strings.Contains(string(h.get(t, "/metrics", false).corpo), `hub_circuit_breaker_estado{conector="brasilapi"} 2`) {
		t.Fatal("métrica do breaker")
	}
	h.fazer(t, http.MethodPost, "/status/conectores/brasilapi/reset", nil, nil)
	h.ext.definir("cnpj", 200)
	if r := h.get(t, "/empresas/"+cnpj, true); r.status != 200 {
		t.Fatalf("%d", r.status)
	}
	if r := h.fazer(t, http.MethodPost, "/status/conectores/nao-existe/reset", nil, nil); r.status != 404 {
		t.Fatalf("%d", r.status)
	}
}

func TestCacheEvitaNovaChamada(t *testing.T) {
	h := novoHub(t)
	h.get(t, "/empresas/"+cnpj, false)
	antes := []int{h.ext.n("cnpj"), h.ext.n("cep"), h.ext.n("viacep"), h.ext.n("clima")}
	h.get(t, "/empresas/"+cnpj, false)
	depois := []int{h.ext.n("cnpj"), h.ext.n("cep"), h.ext.n("viacep"), h.ext.n("clima")}
	if !reflect.DeepEqual(antes, depois) {
		t.Fatalf("antes %v depois %v", antes, depois)
	}
	h.get(t, "/empresas/"+cnpj, true)
	if h.ext.n("cnpj") != antes[0]+1 {
		t.Fatal("no-cache deveria ignorar o cache")
	}
}

func TestCEPEFeriados(t *testing.T) {
	h := novoHub(t)
	if r := h.get(t, "/cep/01310-100", false); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	if r := h.get(t, "/cep/123", false); r.json(t)["erro"] != "cep_invalido" {
		t.Fatal(string(r.corpo))
	}
	h.ext.definir("cep", 500)
	h.ext.definir("viacep", 503)
	r := h.get(t, "/cep/80010000", true)
	if r.status != 503 || r.json(t)["fonte"] != "brasilapi:cep" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	f := h.get(t, "/feriados/2026", false)
	if string(f.corpo) != `{"ano":2026,"feriados":[{"data":"2026-12-25","nome":"Natal","tipo":"national"}],"fonte":"brasilapi"}` {
		t.Fatalf("%s", f.corpo)
	}
	if h.get(t, "/feriados/1800", false).status != 400 {
		t.Fatal("ano inválido")
	}
}

func TestObservabilidade(t *testing.T) {
	h := novoHub(t)
	r := h.fazer(t, http.MethodGet, "/health", nil, map[string]string{"X-Request-ID": "abc-123"})
	if string(r.corpo) != `{"implementacao":"go","status":"ok","store":"memory"}` || r.headers.Get("X-Request-ID") != "abc-123" {
		t.Fatalf("%s %v", r.corpo, r.headers)
	}
	if id := h.fazer(t, http.MethodGet, "/health", nil, map[string]string{"X-Request-ID": "a b"}).headers.Get("X-Request-ID"); len(id) != 32 {
		t.Fatalf("id = %q", id)
	}
	h.get(t, "/empresas/"+cnpj, false)
	texto := string(h.get(t, "/metrics", false).corpo)
	for _, linha := range []string{
		`hub_http_requests_total{metodo="GET",rota="/empresas/{cnpj}",status="200"} 1`,
		`hub_conector_duracao_segundos_bucket{conector="brasilapi",le="+Inf"}`,
		`hub_circuit_breaker_estado{conector="brasilapi"} 0`,
		"# TYPE hub_conector_duracao_segundos histogram",
	} {
		if !strings.Contains(texto, linha) {
			t.Errorf("faltou %q", linha)
		}
	}
	if r := h.get(t, "/nao-existe", false); r.status != 404 || r.json(t)["erro"] != "nao_encontrado" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	if r := h.fazer(t, http.MethodDelete, "/health", nil, nil); r.status != 405 || r.json(t)["erro"] != "metodo_nao_permitido" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
}

// ------------------------------------------------------------------ eventos

func TestEventoDoPainelViraMensagemDeChat(t *testing.T) {
	h := novoHub(t)
	r := h.enviar(t, eventoRun("success"), "")
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	h.ext.mu.Lock()
	defer h.ext.mu.Unlock()
	if got := h.ext.recebidos["chat"]; len(got) != 1 || got[0]["text"] != "Robô Coletor Diário terminou com status success (42 itens)" {
		t.Fatalf("chat = %v", got)
	}
	audit, _ := json.Marshal(h.ext.recebidos["auditoria"][0])
	quer := `{"execucao":{"duracao_ms":330000,"entrega_id":"entrega-1","erro":null,"fim":"09/12/2026 11:05:30","id":"run-1","inicio":"09/12/2026 11:00:00","itens":42,"robo":"COLETOR DIÁRIO","status":"success"},"tipo":"execucao_robo"}`
	if string(audit) != quer {
		t.Fatalf("auditoria = %s", audit)
	}
	id := r.json(t)["evento_id"].(string)
	if h.ext.headers["chat"][0].Get("Idempotency-Key") != id+":robos-fim-execucao-chat:chat-notificacoes" {
		t.Fatal("Idempotency-Key da entrega")
	}
}

func TestAssinatura(t *testing.T) {
	h := novoHub(t)
	corpo := eventoRun("success")
	if r := h.fazer(t, http.MethodPost, "/eventos/painel-robos", corpo, nil); r.status != 401 || r.json(t)["erro"] != "assinatura_ausente" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	r := h.fazer(t, http.MethodPost, "/eventos/painel-robos", corpo, map[string]string{"X-Signature": strings.Repeat("0", 64)})
	if r.status != 401 || r.json(t)["erro"] != "assinatura_invalida" {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	if h.ext.n("chat") != 0 {
		t.Fatal("não deveria entregar")
	}
}

func TestValidacoesDeEntrada(t *testing.T) {
	h := novoHub(t)
	if r := h.fazer(t, http.MethodPost, "/eventos/desconhecida", []byte(`{}`), nil); r.json(t)["erro"] != "origem_desconhecida" {
		t.Fatal(string(r.corpo))
	}
	for _, corpo := range []string{"nao-json", "[]", `{"sem":"event"}`, `{"event":"x"} lixo`} {
		if r := h.enviar(t, []byte(corpo), ""); r.status != 400 || r.json(t)["erro"] != "evento_invalido" {
			t.Fatalf("%q: %d %s", corpo, r.status, r.corpo)
		}
	}
	grande := []byte(`{"event":"x","p":"` + strings.Repeat("a", 300_000) + `"}`)
	if r := h.enviar(t, grande, ""); r.status != 413 {
		t.Fatalf("%d", r.status)
	}
}

func TestIdempotencia(t *testing.T) {
	h := novoHub(t)
	corpo := eventoRun("success")
	primeira := h.enviar(t, corpo, "chave-1")
	segunda := h.enviar(t, corpo, "chave-1")
	if string(primeira.corpo) != string(segunda.corpo) || segunda.headers.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("%s\n%s", primeira.corpo, segunda.corpo)
	}
	if h.ext.n("chat") != 1 {
		t.Fatalf("reentregou: %d", h.ext.n("chat"))
	}
	if r := h.enviar(t, eventoRun("failed"), "chave-1"); r.status != 422 {
		t.Fatalf("%d", r.status)
	}
	if r := h.enviar(t, corpo, strings.Repeat("x", 201)); r.status != 400 {
		t.Fatalf("%d", r.status)
	}
}

func TestXDeliveryIDValeComoChaveDeIdempotencia(t *testing.T) {
	h := novoHub(t)
	corpo := eventoRun("success")
	headers := map[string]string{"Content-Type": "application/json", "X-Signature": assinar(corpo), "X-Delivery-Id": "d-1"}
	primeira := h.fazer(t, http.MethodPost, "/eventos/painel-robos", corpo, headers)
	segunda := h.fazer(t, http.MethodPost, "/eventos/painel-robos", corpo, headers)
	if string(primeira.corpo) != string(segunda.corpo) || segunda.headers.Get("Idempotency-Replayed") != "true" || h.ext.n("chat") != 1 {
		t.Fatalf("%s\n%s", primeira.corpo, segunda.corpo)
	}
	headers["Idempotency-Key"] = "outra" // tem precedência
	if r := h.fazer(t, http.MethodPost, "/eventos/painel-robos", corpo, headers); r.headers.Get("Idempotency-Replayed") != "" {
		t.Fatal("Idempotency-Key deveria ter precedência")
	}
	for i := 0; i < 2; i++ { // origem sem header_idempotencia ignora X-Delivery-Id
		r := h.fazer(t, http.MethodPost, "/eventos/sistema-legado", []byte(`{"event":"x"}`), map[string]string{"X-Delivery-Id": "d-1"})
		if r.headers.Get("Idempotency-Replayed") != "" {
			t.Fatal("sistema-legado não usa X-Delivery-Id")
		}
	}
}

func TestIdempotenciaConcorrenteEntregaUmaVez(t *testing.T) {
	h := novoHub(t)
	h.ext.mu.Lock()
	h.ext.atraso["chat"] = 100 * time.Millisecond
	h.ext.mu.Unlock()
	corpo := eventoRun("success")
	var wg sync.WaitGroup
	status := make([]int, 5)
	for i := range status {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status[i] = h.enviar(t, corpo, "concorrente").status
		}()
	}
	wg.Wait()
	ok := 0
	for _, s := range status {
		if s == 200 {
			ok++
		} else if s != 409 {
			t.Fatalf("status inesperado %v", status)
		}
	}
	if ok < 1 || h.ext.n("chat") != 1 {
		t.Fatalf("status=%v entregas=%d", status, h.ext.n("chat"))
	}
}

func TestRetryEDLQ(t *testing.T) {
	h := novoHub(t)
	h.ext.definir("chat", 503, 502, 200)
	e := h.enviar(t, eventoRun("success"), "").json(t)["entregas"].([]any)[0].(map[string]any)
	if e["status"] != "entregue" || e["tentativas"] != 3.0 {
		t.Fatalf("%v", e)
	}

	h.ext.definir("chat", 500)
	e = h.enviar(t, eventoRun("success"), "").json(t)["entregas"].([]any)[0].(map[string]any)
	if e["status"] != "dlq" || e["tentativas"] != 3.0 || e["erro"] != "http_500" {
		t.Fatalf("%v", e)
	}
	id := e["dlq_id"].(string)
	itens := h.get(t, "/dlq?status=pendente", false).json(t)["itens"].([]any)
	if len(itens) != 1 || itens[0].(map[string]any)["payload"].(map[string]any)["text"] == nil {
		t.Fatalf("%v", itens)
	}
	if r := h.fazer(t, http.MethodPost, "/dlq/"+id+"/retry", nil, nil); r.status != 502 {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	if estados(t, h)["webhook:chat-notificacoes"] != "open" {
		t.Fatal("breaker do destino deveria abrir")
	}
	h.ext.definir("chat", 200)
	h.fazer(t, http.MethodPost, "/status/conectores/webhook:chat-notificacoes/reset", nil, nil)
	r := h.fazer(t, http.MethodPost, "/dlq/"+id+"/retry", nil, nil)
	if r.status != 200 || r.json(t)["status"] != "reprocessado" || r.json(t)["ultimo_erro"] != nil {
		t.Fatalf("%d %s", r.status, r.corpo)
	}
	if r := h.fazer(t, http.MethodPost, "/dlq/"+id+"/retry", nil, nil); r.status != 409 {
		t.Fatalf("%d", r.status)
	}
	if r := h.fazer(t, http.MethodPost, "/dlq/nao-existe/retry", nil, nil); r.status != 404 {
		t.Fatalf("%d", r.status)
	}
	if r := h.get(t, "/dlq?status=xyz", false); r.status != 400 {
		t.Fatalf("%d", r.status)
	}
}

func TestErro4xxVaiDiretoParaDLQEErroDeMapeamento(t *testing.T) {
	h := novoHub(t)
	h.ext.definir("chat", 400)
	e := h.enviar(t, eventoRun("success"), "").json(t)["entregas"].([]any)
	if c := e[0].(map[string]any); c["status"] != "dlq" || c["tentativas"] != 1.0 || c["erro"] != "http_400" {
		t.Fatalf("%v", c)
	}
	corpo := strings.Replace(string(eventoRun("success")), `"2026-12-09T11:05:30.000Z"`, `"ontem"`, 1)
	h.ext.definir("chat", 200)
	e = h.enviar(t, []byte(corpo), "").json(t)["entregas"].([]any)
	if a := e[1].(map[string]any); a["status"] != "erro_mapeamento" || a["erro"] != "data inválida: 'ontem'" {
		t.Fatalf("%v", a)
	}
}
