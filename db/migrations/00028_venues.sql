-- 扫码打卡(码的核对的样例: docs/design/g7-code-verify.md)。和 db/schema/venues.sql、db/schema/zz_factory_code_counters.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS venues (
    venue_id     TEXT     NOT NULL PRIMARY KEY CHECK (length(venue_id) BETWEEN 1 AND 16),
    code_version INTEGER  NOT NULL DEFAULT 1 CHECK (code_version >= 1),
    status       SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2))          -- 1 = 开放,2 = 停用
);

CREATE TABLE IF NOT EXISTS venue_scan_gate (
    member_id       TEXT        NOT NULL PRIMARY KEY CHECK (length(member_id) BETWEEN 1 AND 256),
    last_scanned_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS venue_scans (
    scan_id      TEXT        NOT NULL PRIMARY KEY CHECK (length(scan_id) BETWEEN 1 AND 32),
    member_id    TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 256),
    venue_id     TEXT        NOT NULL REFERENCES venues (venue_id),
    code_version INTEGER     NOT NULL CHECK (code_version >= 1),
    via          TEXT        NOT NULL CHECK (length(via) BETWEEN 1 AND 32),
    scanned_at   TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS venue_scans_member ON venue_scans (member_id, scanned_at);
CREATE INDEX IF NOT EXISTS venue_scans_venue ON venue_scans (venue_id);

CREATE TABLE IF NOT EXISTS factory_code_counters (
    method     TEXT        NOT NULL CHECK (length(method) BETWEEN 1 AND 64),   -- 设计稿里方式的名字(改名 = 计数器从头开始)
    tag        TEXT        NOT NULL CHECK (length(tag) BETWEEN 1 AND 64),      -- 标签的 UID(十六进制)
    counter    BIGINT      NOT NULL CHECK (counter >= 0),
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (method, tag)
);

-- +goose Down
DROP TABLE IF EXISTS factory_code_counters;
DROP TABLE IF EXISTS venue_scans;
DROP TABLE IF EXISTS venue_scan_gate;
DROP TABLE IF EXISTS venues;
