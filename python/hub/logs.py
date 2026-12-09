"""Logs JSON em uma linha, no mesmo formato do slog.JSONHandler da versão Go.

Campos fixos: ``time``, ``level``, ``msg`` e, dentro de uma requisição, ``request_id``.
Campos extras vêm de ``logger.info("msg", extra={"campos": {...}})`` ou do helper ``log``.
"""

from __future__ import annotations

import json
import logging
import sys
from contextvars import ContextVar
from datetime import datetime, timezone
from typing import Any

request_id_var: ContextVar[str | None] = ContextVar("request_id", default=None)

_NIVEIS = {"WARNING": "WARN", "CRITICAL": "ERROR"}


class FormatadorJSON(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        dados: dict[str, Any] = {
            "time": datetime.fromtimestamp(record.created, timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z"),
            "level": _NIVEIS.get(record.levelname, record.levelname),
            "msg": record.getMessage(),
        }
        if rid := request_id_var.get():
            dados["request_id"] = rid
        dados.update(getattr(record, "campos", {}) or {})
        if record.exc_info:
            dados["exc"] = self.formatException(record.exc_info)
        return json.dumps(dados, ensure_ascii=False, default=str, separators=(",", ":"))


def configurar(nivel: str = "INFO") -> None:
    handler = logging.StreamHandler(sys.stdout)
    handler.setFormatter(FormatadorJSON())
    raiz = logging.getLogger()
    raiz.handlers[:] = [handler]
    raiz.setLevel(nivel)
    # O access log do uvicorn é substituído pelo middleware do hub.
    for nome in ("uvicorn", "uvicorn.error", "uvicorn.access"):
        logging.getLogger(nome).handlers[:] = []
        logging.getLogger(nome).propagate = True
    logging.getLogger("uvicorn.access").disabled = True
    logging.getLogger("httpx").setLevel(logging.WARNING)


logger = logging.getLogger("hub")


def log(nivel: int, msg: str, **campos: Any) -> None:
    logger.log(nivel, msg, extra={"campos": campos})
