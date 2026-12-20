-- 平台管理的 DB 结构(人工维护,AI 不可修改)
-- 扫码打卡(码的核对的样例: docs/design/g7-code-verify.md)。码的原文不落库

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
