"""Configuração lida de variáveis de ambiente (mesmos nomes e padrões da versão Go)."""

from __future__ import annotations

import os
from dataclasses import dataclass, field
from pathlib import Path


def _int(nome: str, padrao: int) -> int:
    valor = os.getenv(nome, "")
    try:
        return int(valor)
    except ValueError:
        return padrao


def localizar_contrato() -> Path:
    """CONTRACT_DIR ou o primeiro diretório ``contract/`` subindo a partir do cwd."""
    if explicito := os.getenv("CONTRACT_DIR"):
        return Path(explicito)
    atual = Path.cwd().resolve()
    for pasta in (atual, *atual.parents):
        candidato = pasta / "contract"
        if (candidato / "routes.yaml").is_file():
            return candidato
    return Path("contract")


@dataclass(frozen=True)
class Config:
    host: str = "0.0.0.0"
    port: int = 8001
    brasilapi_url: str = "https://brasilapi.com.br/api"
    viacep_url: str = "https://viacep.com.br/ws"
    openmeteo_url: str = "https://api.open-meteo.com/v1"
    timeout_ms: int = 2000
    retry_tentativas: int = 3
    retry_base_ms: int = 100
    retry_max_ms: int = 2000
    breaker_limite_falhas: int = 5
    breaker_cooldown_ms: int = 30_000
    cache_ttl_ms: int = 300_000
    cache_max_itens: int = 10_000
    idempotencia_ttl_horas: int = 24
    store: str = "memory"
    database_url: str = ""
    contract_dir: Path = field(default_factory=lambda: Path("contract"))
    log_level: str = "INFO"

    @property
    def routes_file(self) -> Path:
        return Path(os.getenv("ROUTES_FILE") or self.contract_dir / "routes.yaml")

    @property
    def openapi_file(self) -> Path:
        return self.contract_dir / "openapi.yaml"

    @property
    def schema_file(self) -> Path:
        return self.contract_dir / "schema.sql"

    @classmethod
    def from_env(cls) -> "Config":
        return cls(
            host=os.getenv("HOST", "0.0.0.0"),
            port=_int("PORT", 8001),
            brasilapi_url=os.getenv("BRASILAPI_URL", cls.brasilapi_url).rstrip("/"),
            viacep_url=os.getenv("VIACEP_URL", cls.viacep_url).rstrip("/"),
            openmeteo_url=os.getenv("OPENMETEO_URL", cls.openmeteo_url).rstrip("/"),
            timeout_ms=_int("CONECTOR_TIMEOUT_MS", 2000),
            retry_tentativas=max(1, _int("RETRY_TENTATIVAS", 3)),
            retry_base_ms=_int("RETRY_BASE_MS", 100),
            retry_max_ms=_int("RETRY_MAX_MS", 2000),
            breaker_limite_falhas=max(1, _int("BREAKER_LIMITE_FALHAS", 5)),
            breaker_cooldown_ms=_int("BREAKER_COOLDOWN_MS", 30_000),
            cache_ttl_ms=_int("CACHE_TTL_MS", 300_000),
            cache_max_itens=_int("CACHE_MAX_ITENS", 10_000),
            idempotencia_ttl_horas=_int("IDEMPOTENCIA_TTL_HORAS", 24),
            store=os.getenv("STORE", "memory"),
            database_url=os.getenv("DATABASE_URL", ""),
            contract_dir=localizar_contrato(),
            log_level=os.getenv("LOG_LEVEL", "INFO").upper(),
        )
