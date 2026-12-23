-- The Azure DevOps provider's own state: the personal-access-token identities
-- Paca connects with (tokens and service-hook secrets encrypted) and the setup
-- sessions that tie a token-form round trip together.
-- Run with search_path = plugin_data_com_paca_azuredevops, public.

CREATE TABLE IF NOT EXISTS azure_identities (
    id                 UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    host               TEXT        NOT NULL,
    organization       TEXT        NOT NULL,
    user_id            TEXT        NOT NULL,
    account            TEXT        NOT NULL,
    display_name       TEXT        NOT NULL DEFAULT '',
    token_enc          TEXT        NOT NULL,
    read_token_enc     TEXT        NOT NULL DEFAULT '',
    webhook_secret_enc TEXT        NOT NULL,
    -- Entered by the user: Azure DevOps does not tell a token its own expiry.
    expires_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One row per identity-setup attempt. state is the single-use nonce core echoes
-- back when the token form is submitted.
CREATE TABLE IF NOT EXISTS azure_setup_sessions (
    state        TEXT        PRIMARY KEY,
    scope        TEXT        NOT NULL DEFAULT 'shared',
    agent_id     TEXT        NOT NULL DEFAULT '',
    host         TEXT        NOT NULL,
    completed_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
