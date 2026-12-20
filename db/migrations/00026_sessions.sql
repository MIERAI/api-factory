-- 登录会话(按条件改 / 删多行的样例: docs/design/g13-multi-row-writes.md)。和 db/schema/sessions.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS site_users (
    user_id   TEXT        NOT NULL PRIMARY KEY CHECK (length(user_id) BETWEEN 1 AND 32),
    status    INTEGER     NOT NULL DEFAULT 1 CHECK (status IN (1, 2)),   -- 1 正常,2 已注销(墓碑,行保留)
    closed_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS web_sessions (
    session_id    TEXT        NOT NULL PRIMARY KEY CHECK (length(session_id) BETWEEN 1 AND 32),
    user_id       TEXT        NOT NULL CHECK (length(user_id) BETWEEN 1 AND 32),   -- 不加外键: 例子只准备接口用到的表
    created_at    TIMESTAMPTZ NOT NULL,
    revoked_at    TIMESTAMPTZ,
    revoke_reason INTEGER     CHECK (revoke_reason IN (1, 2, 3))                  -- 1 本人全部退出,2 运营强制退出,3 注销
);
CREATE INDEX IF NOT EXISTS web_sessions_user_idx ON web_sessions (user_id, created_at);

CREATE TABLE IF NOT EXISTS inbox_items (
    item_id    TEXT        NOT NULL PRIMARY KEY CHECK (length(item_id) BETWEEN 1 AND 32),
    user_id    TEXT        NOT NULL CHECK (length(user_id) BETWEEN 1 AND 32),
    title      TEXT        NOT NULL CHECK (length(title) BETWEEN 1 AND 100),
    read_at    TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS inbox_items_user_idx ON inbox_items (user_id);

CREATE TABLE IF NOT EXISTS session_resets (
    id          BIGSERIAL   PRIMARY KEY,
    user_id     TEXT        NOT NULL CHECK (length(user_id) BETWEEN 1 AND 32),
    operator_id TEXT        NOT NULL CHECK (length(operator_id) BETWEEN 1 AND 256),   -- 运营的标识(认证器给的)
    reason      TEXT        NOT NULL CHECK (length(reason) BETWEEN 1 AND 200),
    revoked     INTEGER     NOT NULL CHECK (revoked >= 0),                            -- 这次作废了几个会话
    reset_at    TIMESTAMPTZ NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS session_resets;
DROP TABLE IF EXISTS inbox_items;
DROP TABLE IF EXISTS web_sessions;
DROP TABLE IF EXISTS site_users;
