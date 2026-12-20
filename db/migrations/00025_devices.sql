-- 设备登录(账号类写接口的样例: docs/design/g5-small-writes.md)。和 db/schema/devices.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS device_users (
    user_id    TEXT        NOT NULL PRIMARY KEY CHECK (length(user_id) BETWEEN 1 AND 32),   -- U + 16 个随机字符
    created_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS user_devices (
    device_id    TEXT        NOT NULL PRIMARY KEY CHECK (length(device_id) BETWEEN 1 AND 32),  -- D + 16 个随机字符
    user_id      TEXT        NOT NULL CHECK (length(user_id) BETWEEN 1 AND 32),
    token_digest TEXT        NOT NULL UNIQUE CHECK (length(token_digest) BETWEEN 1 AND 128),    -- SHA-256(凭证) 的十六进制
    label        TEXT        NOT NULL DEFAULT '' CHECK (length(label) <= 40),
    created_at   TIMESTAMPTZ NOT NULL,
    revoked_at   TIMESTAMPTZ,
    revoke_reason INTEGER    CHECK (revoke_reason IN (1, 2))                                     -- 1 本人作废,2 其他
);

CREATE TABLE IF NOT EXISTS login_locks (
    user_id      TEXT        NOT NULL PRIMARY KEY CHECK (length(user_id) BETWEEN 1 AND 32),
    failures     INTEGER     NOT NULL DEFAULT 0 CHECK (failures >= 0),
    locked_until TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS lock_resets (
    id          BIGSERIAL   PRIMARY KEY,
    user_id     TEXT        NOT NULL CHECK (length(user_id) BETWEEN 1 AND 32),
    operator_id TEXT        NOT NULL CHECK (length(operator_id) BETWEEN 1 AND 256),   -- 运营的标识(认证器给的)
    reason      TEXT        NOT NULL CHECK (length(reason) BETWEEN 1 AND 200),
    was_locked  BOOLEAN     NOT NULL,
    reset_at    TIMESTAMPTZ NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS lock_resets;
DROP TABLE IF EXISTS login_locks;
DROP TABLE IF EXISTS user_devices;
DROP TABLE IF EXISTS device_users;
