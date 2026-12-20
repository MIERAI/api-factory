-- 邀请码(随机码和摘要的样例: docs/design/g2-random-digest.md)。和 db/schema/invites.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS invites (
    code_digest TEXT        NOT NULL PRIMARY KEY CHECK (length(code_digest) BETWEEN 1 AND 128),  -- HMAC-SHA256(INVITE_KEY) 的十六进制
    owner_id    TEXT        NOT NULL CHECK (length(owner_id) BETWEEN 1 AND 256),                -- 发码的人(登录者)
    created_at  TIMESTAMPTZ NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    uses        INTEGER     NOT NULL DEFAULT 0 CHECK (uses >= 0),                                  -- 用过的次数(只能用一次由用码的条件保证)
    used_by     TEXT        CHECK (length(used_by) BETWEEN 1 AND 256),
    used_at     TIMESTAMPTZ
);

-- +goose Down
DROP TABLE IF EXISTS invites;
