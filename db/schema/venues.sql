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
