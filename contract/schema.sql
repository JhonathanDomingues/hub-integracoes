-- Esquema do store Postgres (STORE=postgres), comum às duas implementações.
-- Cada versão executa este arquivo na inicialização; tudo é idempotente.

CREATE TABLE IF NOT EXISTS idempotencia (
    chave           TEXT PRIMARY KEY,          -- "<origem>:<Idempotency-Key>"
    hash_corpo      TEXT NOT NULL,             -- sha256 hex do corpo bruto
    status          TEXT NOT NULL,             -- em_andamento | concluido
    resposta_status INTEGER,
    resposta_corpo  TEXT,                      -- bytes exatos da resposta original
    criado_em       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expira_em       TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idempotencia_expira_em ON idempotencia (expira_em);

CREATE TABLE IF NOT EXISTS dlq (
    id            TEXT PRIMARY KEY,
    evento_id     TEXT NOT NULL,
    origem        TEXT NOT NULL,
    evento        TEXT NOT NULL,
    rota          TEXT NOT NULL,
    destino       TEXT NOT NULL,
    payload       TEXT NOT NULL,               -- JSON já mapeado
    tentativas    INTEGER NOT NULL,
    ultimo_erro   TEXT,
    status        TEXT NOT NULL,               -- pendente | reprocessado
    criado_em     TIMESTAMPTZ NOT NULL,
    atualizado_em TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS dlq_status_criado_em ON dlq (status, criado_em);
