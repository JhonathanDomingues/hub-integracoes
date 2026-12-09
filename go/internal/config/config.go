// Pacote config lê a configuração do ambiente (mesmos nomes e padrões da versão Python).
package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config reúne tudo o que o hub precisa para subir.
type Config struct {
	Host                string
	Port                int
	BrasilAPIURL        string
	ViaCEPURL           string
	OpenMeteoURL        string
	Timeout             time.Duration
	RetryTentativas     int
	RetryBase           time.Duration
	RetryMax            time.Duration
	BreakerLimiteFalhas int
	BreakerCooldown     time.Duration
	CacheTTL            time.Duration
	CacheMaxItens       int
	IdempotenciaTTL     time.Duration
	Store               string
	DatabaseURL         string
	ContractDir         string
	RoutesFile          string
	LogLevel            string
}

// Padrao devolve a configuração padrão, apontando para as APIs públicas reais.
func Padrao() Config {
	return Config{
		Host:                "0.0.0.0",
		Port:                8002,
		BrasilAPIURL:        "https://brasilapi.com.br/api",
		ViaCEPURL:           "https://viacep.com.br/ws",
		OpenMeteoURL:        "https://api.open-meteo.com/v1",
		Timeout:             2 * time.Second,
		RetryTentativas:     3,
		RetryBase:           100 * time.Millisecond,
		RetryMax:            2 * time.Second,
		BreakerLimiteFalhas: 5,
		BreakerCooldown:     30 * time.Second,
		CacheTTL:            5 * time.Minute,
		CacheMaxItens:       10_000,
		IdempotenciaTTL:     24 * time.Hour,
		Store:               "memory",
		ContractDir:         "contract",
		LogLevel:            "INFO",
	}
}

// DoAmbiente aplica as variáveis de ambiente sobre o padrão.
func DoAmbiente() Config {
	c := Padrao()
	c.Host = texto("HOST", c.Host)
	c.Port = inteiro("PORT", c.Port)
	c.BrasilAPIURL = strings.TrimRight(texto("BRASILAPI_URL", c.BrasilAPIURL), "/")
	c.ViaCEPURL = strings.TrimRight(texto("VIACEP_URL", c.ViaCEPURL), "/")
	c.OpenMeteoURL = strings.TrimRight(texto("OPENMETEO_URL", c.OpenMeteoURL), "/")
	c.Timeout = ms("CONECTOR_TIMEOUT_MS", c.Timeout)
	c.RetryTentativas = max(1, inteiro("RETRY_TENTATIVAS", c.RetryTentativas))
	c.RetryBase = ms("RETRY_BASE_MS", c.RetryBase)
	c.RetryMax = ms("RETRY_MAX_MS", c.RetryMax)
	c.BreakerLimiteFalhas = max(1, inteiro("BREAKER_LIMITE_FALHAS", c.BreakerLimiteFalhas))
	c.BreakerCooldown = ms("BREAKER_COOLDOWN_MS", c.BreakerCooldown)
	c.CacheTTL = ms("CACHE_TTL_MS", c.CacheTTL)
	c.CacheMaxItens = inteiro("CACHE_MAX_ITENS", c.CacheMaxItens)
	c.IdempotenciaTTL = time.Duration(inteiro("IDEMPOTENCIA_TTL_HORAS", 24)) * time.Hour
	c.Store = texto("STORE", c.Store)
	c.DatabaseURL = os.Getenv("DATABASE_URL")
	c.ContractDir = LocalizarContrato()
	c.RoutesFile = texto("ROUTES_FILE", filepath.Join(c.ContractDir, "routes.yaml"))
	c.LogLevel = strings.ToUpper(texto("LOG_LEVEL", c.LogLevel))
	return c
}

// ArquivoRotas devolve o routes.yaml em uso.
func (c Config) ArquivoRotas() string {
	if c.RoutesFile != "" {
		return c.RoutesFile
	}
	return filepath.Join(c.ContractDir, "routes.yaml")
}

// LocalizarContrato usa CONTRACT_DIR ou sobe a partir do cwd até achar contract/routes.yaml.
func LocalizarContrato() string {
	if d := os.Getenv("CONTRACT_DIR"); d != "" {
		return d
	}
	atual, err := os.Getwd()
	if err != nil {
		return "contract"
	}
	for {
		candidato := filepath.Join(atual, "contract")
		if _, err := os.Stat(filepath.Join(candidato, "routes.yaml")); err == nil {
			return candidato
		}
		pai := filepath.Dir(atual)
		if pai == atual {
			return "contract"
		}
		atual = pai
	}
}

func texto(chave, padrao string) string {
	if v := os.Getenv(chave); v != "" {
		return v
	}
	return padrao
}

func inteiro(chave string, padrao int) int {
	if v, err := strconv.Atoi(os.Getenv(chave)); err == nil {
		return v
	}
	return padrao
}

func ms(chave string, padrao time.Duration) time.Duration {
	if v, err := strconv.Atoi(os.Getenv(chave)); err == nil {
		return time.Duration(v) * time.Millisecond
	}
	return padrao
}
