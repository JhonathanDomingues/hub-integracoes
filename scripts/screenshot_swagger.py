"""Captura o Swagger UI de uma das versões (o contrato é o mesmo) em docs/swagger.png.

    python scripts/screenshot_swagger.py [URL]   # padrão: http://127.0.0.1:8001/docs

Requer: playwright + chromium (o Swagger UI carrega os assets do jsDelivr).
"""

from __future__ import annotations

import sys
from pathlib import Path

from playwright.sync_api import sync_playwright

URL = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8001/docs"
SAIDA = Path(__file__).resolve().parents[1] / "docs" / "swagger.png"

with sync_playwright() as p:
    navegador = p.chromium.launch()
    pagina = navegador.new_page(viewport={"width": 1280, "height": 2200}, device_scale_factor=1.5)
    pagina.goto(URL, wait_until="networkidle")
    pagina.wait_for_selector(".opblock-summary", timeout=30_000)
    # visão geral: todas as operações do contrato, sem a seção de schemas
    pagina.add_style_tag(content=".swagger-ui .models { display: none } .swagger-ui .info { margin: 20px 0 }")
    pagina.wait_for_timeout(500)
    fim = pagina.evaluate("Math.max(...[...document.querySelectorAll('.opblock-tag-section')].map(e => e.getBoundingClientRect().bottom))")
    pagina.screenshot(path=str(SAIDA), clip={"x": 0, "y": 0, "width": 1280, "height": fim + 30})
    navegador.close()
print(f"docs/swagger.png ({URL})")
