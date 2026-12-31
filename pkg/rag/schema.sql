-- Victoria Gateway RAG store schema. Run this once against the Postgres
-- database named in config.yaml's rag.postgres_dsn before setting
-- rag.enabled: true.
--
-- Requires the pgvector extension to be installed at the OS/package level
-- first (e.g. `apt install postgresql-16-pgvector` on the DB host) —
-- CREATE EXTENSION below only registers it inside this database, it can't
-- install the extension binary itself.
--
-- Vector dimension is 1024, matching bge-m3's dense embedding output. If
-- you configure a different rag.embedding_model, check its output
-- dimension and adjust the `vector(1024)` column below to match before
-- running this — pgvector enforces the declared dimension per column.
--
-- status is 'pending' or 'confirmed'. A row starts pending the moment an
-- alert is analyzed (see rag.Gitea) — nothing about a pending row is
-- verified truth yet, so Search only ever returns confirmed rows (see
-- store.go). A row becomes confirmed once a human resolution is attached
-- (either via `victoria-gateway note` directly, or via `victoria-gateway
-- sync` reading the closing comment off the linked Gitea issue).

CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE IF NOT EXISTS incidents (
    id                 BIGSERIAL PRIMARY KEY,
    alert_name         TEXT NOT NULL,
    host               TEXT NOT NULL DEFAULT '',
    log_excerpt        TEXT NOT NULL DEFAULT '',
    summary            TEXT NOT NULL DEFAULT '',
    resolution         TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'confirmed')),
    gitea_issue_number BIGINT,
    embedding          vector(1024) NOT NULL,
    embedding_model    TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    confirmed_at       TIMESTAMPTZ,
    -- Set when an operator batch-confirms a group of identical recurring
    -- alerts from /pending: every row but the representative points at
    -- the representative's id. It keeps the duplicates out of RAG
    -- retrieval (see PGStore.Search) without deleting or hiding them —
    -- they are still real alerts that fired and still show in /incidents.
    dup_of             BIGINT
);

-- A fresh install gets embedding_model for free from CREATE TABLE above.
-- An existing deployment from before this column existed should run
-- migrate_0002_embedding_model.sql instead (see that file) — a fresh
-- install does not need it.

-- Only the representative of a confirmed duplicate group is offered to
-- the LLM as a retrieval example, so Search filters on dup_of IS NULL.
CREATE INDEX IF NOT EXISTS incidents_dup_of_idx
    ON incidents (dup_of)
 WHERE dup_of IS NOT NULL;

-- Backs the (alert_name, host) grouping the batch-confirm UI lists.
CREATE INDEX IF NOT EXISTS incidents_pending_group_idx
    ON incidents (alert_name, host)
 WHERE status = 'pending';

-- An existing deployment from before dup_of existed should run
-- migrate_0003_dup_of.sql instead of re-running this file.

-- HNSW over cosine distance, matching the `<=>` operator PGStore.Search
-- uses in pkg/rag/store.go. Built after rows exist (or empty is fine too
-- — HNSW builds incrementally as rows are inserted).
CREATE INDEX IF NOT EXISTS incidents_embedding_hnsw_idx
    ON incidents USING hnsw (embedding vector_cosine_ops);

-- Sync (see cmd/victoria-gateway/sync.go) needs to find pending rows with
-- a linked Gitea issue without a full table scan.
CREATE INDEX IF NOT EXISTS incidents_pending_gitea_idx
    ON incidents (gitea_issue_number) WHERE status = 'pending' AND gitea_issue_number IS NOT NULL;

-- pkg/audit's table, for rag.audit_log: true. Lives in this file (not a
-- separate migration) because CREATE TABLE/INDEX IF NOT EXISTS makes
-- re-running this whole file against an already-provisioned database safe
-- — an existing deployment just gains this table the next time it runs
-- schema.sql, same as a fresh install.
CREATE TABLE IF NOT EXISTS audit_log (
    id     BIGSERIAL PRIMARY KEY,
    at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor  TEXT NOT NULL,
    action TEXT NOT NULL,
    target TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS audit_log_at_idx ON audit_log (at DESC);

-- pkg/outbox's table, for webhook_outbox: true. Same reasoning as
-- audit_log above: IF NOT EXISTS makes re-running this file against an
-- existing database safe, so an upgrade just re-runs schema.sql. A row
-- is an alert accepted with a 202 whose analysis hasn't finished yet; it
-- is deleted when the analysis finishes, and whatever is left at the next
-- start was cut short by a restart and gets run again.
CREATE TABLE IF NOT EXISTS analysis_outbox (
    id          BIGSERIAL PRIMARY KEY,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    fingerprint TEXT NOT NULL DEFAULT '',
    alert       TEXT NOT NULL,
    attempts    INT NOT NULL DEFAULT 0
);

-- pkg/hastate's tables, for ha.enabled: true (running more than one
-- replica against this database). Same reasoning as audit_log and
-- analysis_outbox above: everything is IF NOT EXISTS, so an existing
-- deployment gets them by re-running this file. A gateway without
-- ha.enabled never reads or writes any of them. See pkg/hastate's
-- package doc for what each one replaces.

-- Who owns an unfinished analysis: the replica_id of the process that
-- accepted it (NULL for rows written without ha.enabled). With several
-- replicas, a row is only re-run once its owner has stopped
-- heartbeating in ha_replicas — otherwise it is an analysis another
-- live replica is still working on.
ALTER TABLE analysis_outbox ADD COLUMN IF NOT EXISTS owner TEXT;

-- One row per running replica, refreshed every few seconds. Rows whose
-- heartbeat is older than ha.lease_sec belong to dead replicas.
CREATE TABLE IF NOT EXISTS ha_replicas (
    replica_id   TEXT PRIMARY KEY,
    started_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Leader lease: at most one row per name, held by holder until
-- expires_at (database clock). epoch goes up every time a different
-- replica takes it.
CREATE TABLE IF NOT EXISTS ha_leader (
    name       TEXT PRIMARY KEY,
    holder     TEXT NOT NULL,
    epoch      BIGINT NOT NULL DEFAULT 1,
    expires_at TIMESTAMPTZ NOT NULL
);

-- The 10-minute duplicate-delivery filter, shared: a fingerprint is
-- "already being handled" while claimed_at is inside the window.
CREATE TABLE IF NOT EXISTS ha_dedup (
    fingerprint TEXT PRIMARY KEY,
    claimed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    claimed_by  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS ha_dedup_claimed_at_idx ON ha_dedup (claimed_at);

-- escalation.max_per_hour, shared: one fixed one-hour window per name.
CREATE TABLE IF NOT EXISTS ha_rate_window (
    name         TEXT PRIMARY KEY,
    window_start TIMESTAMPTZ NOT NULL,
    used         INT NOT NULL DEFAULT 0
);

-- Single-use action buttons (Telegram today), so a press can be handled
-- by whichever replica polls, not only the one that sent the button.
-- scope keeps different chat integrations' buttons apart.
CREATE TABLE IF NOT EXISTS ha_buttons (
    nonce      TEXT PRIMARY KEY,
    scope      TEXT NOT NULL DEFAULT 'telegram',
    kind       TEXT NOT NULL,
    payload    TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    used       BOOLEAN NOT NULL DEFAULT false
);

CREATE INDEX IF NOT EXISTS ha_buttons_expires_at_idx ON ha_buttons (expires_at);

-- Maintenance windows as last set by PUT /maintenance-windows (or by the
-- config file at start), so every replica applies the same set.
-- config_hash is the hash of config.yaml's maintenance_windows the row
-- was based on: a replica started with a different config.yaml takes
-- its config's windows instead of the stored ones.
CREATE TABLE IF NOT EXISTS ha_maintenance_windows (
    id          INT PRIMARY KEY CHECK (id = 1),
    defs        TEXT NOT NULL,
    config_hash TEXT NOT NULL,
    version     BIGINT NOT NULL DEFAULT 1,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Was the analysis right? One row per incident: whether it was escalated
-- (written at capture time; NULL for incidents captured before this
-- table existed) and a person's verdict from /pending/{id} or
-- /incidents/{id}. Kept apart from incidents so a binary running without
-- this table, or an older binary running with it, behaves as before.
-- To roll back: run the previous version; DROP TABLE incident_judgments
-- only if the verdicts themselves are no longer wanted.
CREATE TABLE IF NOT EXISTS incident_judgments (
    incident_id BIGINT PRIMARY KEY REFERENCES incidents(id) ON DELETE CASCADE,
    escalated   BOOLEAN,
    verdict     TEXT NOT NULL DEFAULT '' CHECK (verdict IN ('', 'correct', 'wrong')),
    verdict_by  TEXT NOT NULL DEFAULT '',
    verdict_at  TIMESTAMPTZ,
    -- a person pressed "escalate now", so a wrong verdict is not a missed escalation
    escalated_by_button BOOLEAN NOT NULL DEFAULT false
);
