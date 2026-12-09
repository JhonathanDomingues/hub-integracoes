// Comando bench: gerador de carga simples (concorrência fixa, duração fixa).
//
// Mede req/s, latência (p50/p95/p99) e, se -pid for passado, o RSS do processo
// alvo (amostrado em /proc/PID/status) e o tempo de CPU que ele consumiu
// (/proc/PID/stat). Só biblioteca padrão.
//
//	go run . -url http://localhost:8002/cep/01310100 -c 64 -d 15s -pid 1234 -nome go
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cabecalhos []string

func (c *cabecalhos) String() string     { return strings.Join(*c, ", ") }
func (c *cabecalhos) Set(v string) error { *c = append(*c, v); return nil }

// Resultado é uma linha do arquivo de saída (JSON).
type Resultado struct {
	Nome         string  `json:"nome"`
	Cenario      string  `json:"cenario"`
	URL          string  `json:"url"`
	Concorrencia int     `json:"concorrencia"`
	DuracaoS     float64 `json:"duracao_s"`
	Requisicoes  int     `json:"requisicoes"`
	Erros        int64   `json:"erros"`
	ReqPorSeg    float64 `json:"req_por_seg"`
	P50ms        float64 `json:"p50_ms"`
	P95ms        float64 `json:"p95_ms"`
	P99ms        float64 `json:"p99_ms"`
	MaxMs        float64 `json:"max_ms"`
	RSSOciosoMiB float64 `json:"rss_ocioso_mib"`
	RSSPicoMiB   float64 `json:"rss_pico_mib"`
	CPUSegundos  float64 `json:"cpu_segundos"`
	ReqPorCPUSeg float64 `json:"req_por_cpu_seg"`
}

func rssKiB(pid int) float64 {
	dados, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, linha := range strings.Split(string(dados), "\n") {
		if strings.HasPrefix(linha, "VmRSS:") {
			campos := strings.Fields(linha)
			v, _ := strconv.ParseFloat(campos[1], 64)
			return v
		}
	}
	return 0
}

// cpuTicks soma utime+stime (campos 14 e 15 de /proc/PID/stat), em ticks de 1/100 s.
func cpuTicks(pid int) float64 {
	dados, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(dados)
	campos := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	u, _ := strconv.ParseFloat(campos[11], 64)
	k, _ := strconv.ParseFloat(campos[12], 64)
	return u + k
}

func percentil(ordenado []time.Duration, p float64) float64 {
	if len(ordenado) == 0 {
		return 0
	}
	i := int(p/100*float64(len(ordenado))+0.5) - 1
	i = max(0, min(i, len(ordenado)-1))
	return float64(ordenado[i].Microseconds()) / 1000
}

func carga(ctx context.Context, cliente *http.Client, url string, hs []string, c int, registrar bool) ([]time.Duration, int64) {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		todas []time.Duration
		erros atomic.Int64
	)
	for w := 0; w < c; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			locais := make([]time.Duration, 0, 4096)
			for ctx.Err() == nil {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				for _, h := range hs {
					k, v, _ := strings.Cut(h, ":")
					req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
				}
				inicio := time.Now()
				resp, err := cliente.Do(req)
				if err != nil {
					if ctx.Err() == nil {
						erros.Add(1)
					}
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					erros.Add(1)
					continue
				}
				if registrar {
					locais = append(locais, time.Since(inicio))
				}
			}
			mu.Lock()
			todas = append(todas, locais...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return todas, erros.Load()
}

func main() {
	var (
		url     = flag.String("url", "", "URL alvo (GET)")
		c       = flag.Int("c", 64, "concorrência (requisições simultâneas)")
		d       = flag.Duration("d", 15*time.Second, "duração da medição")
		aquecer = flag.Duration("aquecer", 3*time.Second, "aquecimento (não medido)")
		pid     = flag.Int("pid", 0, "PID do servidor para medir RSS e CPU")
		nome    = flag.String("nome", "", "rótulo da implementação")
		cenario = flag.String("cenario", "", "rótulo do cenário")
		saida   = flag.String("saida", "", "arquivo JSONL para acrescentar o resultado")
		hs      cabecalhos
	)
	flag.Var(&hs, "H", "header 'Nome: valor' (pode repetir)")
	flag.Parse()
	if *url == "" {
		fmt.Fprintln(os.Stderr, "uso: bench -url URL [-c 64] [-d 15s] [-pid PID]")
		os.Exit(2)
	}

	transporte := http.DefaultTransport.(*http.Transport).Clone()
	transporte.MaxIdleConnsPerHost = *c * 2
	cliente := &http.Client{Transport: transporte, Timeout: 30 * time.Second}

	ociosoKiB := 0.0
	if *pid > 0 {
		ociosoKiB = rssKiB(*pid)
	}
	ctxAq, cancelar := context.WithTimeout(context.Background(), *aquecer)
	carga(ctxAq, cliente, *url, hs, *c, false)
	cancelar()

	var picoKiB atomic.Uint64
	pararAmostra := make(chan struct{})
	if *pid > 0 {
		go func() {
			t := time.NewTicker(100 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-pararAmostra:
					return
				case <-t.C:
					if v := uint64(rssKiB(*pid)); v > picoKiB.Load() {
						picoKiB.Store(v)
					}
				}
			}
		}()
	}
	cpuAntes := cpuTicks(*pid)
	inicio := time.Now()
	ctx, cancelar := context.WithTimeout(context.Background(), *d)
	latencias, erros := carga(ctx, cliente, *url, hs, *c, true)
	cancelar()
	decorrido := time.Since(inicio).Seconds()
	close(pararAmostra)
	cpu := (cpuTicks(*pid) - cpuAntes) / 100

	sort.Slice(latencias, func(i, j int) bool { return latencias[i] < latencias[j] })
	r := Resultado{
		Nome: *nome, Cenario: *cenario, URL: *url, Concorrencia: *c, DuracaoS: decorrido,
		Requisicoes: len(latencias), Erros: erros, ReqPorSeg: float64(len(latencias)) / decorrido,
		P50ms: percentil(latencias, 50), P95ms: percentil(latencias, 95), P99ms: percentil(latencias, 99),
		RSSOciosoMiB: ociosoKiB / 1024, RSSPicoMiB: float64(picoKiB.Load()) / 1024, CPUSegundos: cpu,
	}
	if len(latencias) > 0 {
		r.MaxMs = float64(latencias[len(latencias)-1].Microseconds()) / 1000
	}
	if cpu > 0 {
		r.ReqPorCPUSeg = float64(len(latencias)) / cpu
	}
	linha, _ := json.Marshal(r)
	fmt.Println(string(linha))
	if *saida != "" {
		f, err := os.OpenFile(*saida, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		_, _ = f.Write(append(linha, '\n'))
	}
}
