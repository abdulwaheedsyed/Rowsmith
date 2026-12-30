-- Saved migration setups. They refer to connections by id and hold what the
-- person chose in the plan review, never secrets or definitions read from a
-- database (see migrate.Choices).
CREATE TABLE migration_templates (
    id              TEXT PRIMARY KEY,
    owner_id        TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    visibility      TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'team')),
    source_id       TEXT REFERENCES connections (id) ON DELETE SET NULL,
    source_name     TEXT NOT NULL,              -- the connection's name when saved, kept if it goes
    source_engine   TEXT NOT NULL,
    source_database TEXT NOT NULL DEFAULT '',
    source_schema   TEXT NOT NULL DEFAULT '',
    target_id       TEXT REFERENCES connections (id) ON DELETE SET NULL,
    target_name     TEXT NOT NULL,
    target_engine   TEXT NOT NULL,
    target_database TEXT NOT NULL DEFAULT '',
    target_schema   TEXT NOT NULL DEFAULT '',
    tables          INTEGER NOT NULL DEFAULT 0, -- how many it copies
    new_tables      INTEGER NOT NULL DEFAULT 0, -- also copy tables added to the source later
    choices         TEXT NOT NULL,              -- migrate.Choices (JSON)
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX migration_templates_owner ON migration_templates (owner_id);

-- The template a run came from, if any.
ALTER TABLE migrations ADD COLUMN template_id TEXT REFERENCES migration_templates (id) ON DELETE SET NULL;
CREATE INDEX migrations_template ON migrations (template_id, user_id, started_at DESC) WHERE template_id IS NOT NULL;
