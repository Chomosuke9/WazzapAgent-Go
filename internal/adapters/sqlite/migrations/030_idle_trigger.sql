ALTER TABLE agent_configs
    ADD COLUMN trigger_idle_min INTEGER NOT NULL DEFAULT 0 CHECK (trigger_idle_min >= 0);

ALTER TABLE agent_configs
    ADD COLUMN trigger_idle_max INTEGER NOT NULL DEFAULT 0 CHECK (trigger_idle_max >= 0);

-- One durable idle count per chat: allowlisted group messages that woke no
-- trigger, since the Agent last replied. It lives outside agent_configs so
-- counting a message never bumps the chat's config version.
CREATE TABLE chat_idle_state (
    tenant_id     TEXT    NOT NULL,
    account_id    TEXT    NOT NULL,
    chat_id       TEXT    NOT NULL,
    message_count INTEGER NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, account_id, chat_id),
    FOREIGN KEY (tenant_id, account_id, chat_id) REFERENCES chats(tenant_id, account_id, id) ON DELETE CASCADE
);
