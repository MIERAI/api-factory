-- 可以乱序到达的 NFC 标签的样例(docs/design/g7-code-verify.md §3.3)。和 db/schema/venues.sql、db/schema/zz_factory_code_windows.sql 相同。

-- +goose Up
-- 每碰一次生成新签名的 NFC 标签的登记(计数标签 + 乱序的样例: TapVenue)
CREATE TABLE IF NOT EXISTS venue_tags (
    tag_id   TEXT     NOT NULL PRIMARY KEY CHECK (length(tag_id) BETWEEN 1 AND 16),
    uid      TEXT     NOT NULL UNIQUE CHECK (uid ~ '^[0-9A-F]{14}$'),
    write_no INTEGER  NOT NULL CHECK (write_no >= 1),                            -- 现在有效的是第几次写的(重写 = 加 1,旧的 URL 作废)
    venue_id TEXT     NOT NULL REFERENCES venues (venue_id),
    status   SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2))                -- 1 = 启用,2 = 停用
);
CREATE INDEX IF NOT EXISTS venue_tags_venue ON venue_tags (venue_id);

CREATE TABLE IF NOT EXISTS venue_taps (
    tap_id    TEXT        NOT NULL PRIMARY KEY CHECK (length(tap_id) BETWEEN 1 AND 32),
    member_id TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 256),
    venue_id  TEXT        NOT NULL REFERENCES venues (venue_id),
    tag_id    TEXT        NOT NULL REFERENCES venue_tags (tag_id),
    tapped_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS venue_taps_member ON venue_taps (member_id, tapped_at);
CREATE INDEX IF NOT EXISTS venue_taps_venue ON venue_taps (venue_id);
CREATE INDEX IF NOT EXISTS venue_taps_tag ON venue_taps (tag_id);

CREATE TABLE IF NOT EXISTS factory_code_windows (
    method     TEXT        NOT NULL CHECK (length(method) BETWEEN 1 AND 64),   -- 设计稿里方式的名字(改名 = 从头开始)
    tag        TEXT        NOT NULL CHECK (length(tag) BETWEEN 1 AND 64),      -- 标签的 UID(十六进制)
    code       TEXT        NOT NULL CHECK (length(code) BETWEEN 1 AND 512),    -- 码里签过名的固定部分(字段1.字段2…;不含签名)
    counter    BIGINT      NOT NULL CHECK (counter >= 0),                      -- 认过的最大的计数器
    seen       BIGINT      NOT NULL CHECK (seen > 0),                          -- 第 i 位 = counter - i 用过
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (method, tag, code)
);

-- +goose Down
DROP TABLE IF EXISTS factory_code_windows;
DROP TABLE IF EXISTS venue_taps;
DROP TABLE IF EXISTS venue_tags;
