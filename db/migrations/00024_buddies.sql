-- 好友(双向的关系、数量上限、对方已注销的样例: docs/design/g4-pairs-limits.md)。和 db/schema/buddies.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS members (
    member_id   TEXT        NOT NULL PRIMARY KEY CHECK (length(member_id) BETWEEN 1 AND 64),
    state       INTEGER     NOT NULL DEFAULT 1 CHECK (state IN (1, 2)),                -- 1 正常 / 2 已注销(墓碑: 行留着)
    joined_at   TIMESTAMPTZ NOT NULL
);

-- 好友关系: 双向各一行((a, b) 和 (b, a) 同一个事务里写、同一个事务里删)
CREATE TABLE IF NOT EXISTS buddy_links (
    member_id   TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 64),
    buddy_id    TEXT        NOT NULL CHECK (length(buddy_id) BETWEEN 1 AND 64),
    since       TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (member_id, buddy_id),
    CHECK (member_id <> buddy_id)
);

-- 好友的个数(上限用的计数: 加好友 +1、删好友 -1,和关系的行同一个事务)
CREATE TABLE IF NOT EXISTS buddy_counts (
    member_id   TEXT        NOT NULL PRIMARY KEY CHECK (length(member_id) BETWEEN 1 AND 64),
    n           INTEGER     NOT NULL DEFAULT 0 CHECK (n >= 0 AND n <= 500)        -- 上限 500(AddBuddy 的条件;数据库兜底)
);

-- +goose Down
DROP TABLE IF EXISTS buddy_counts;
DROP TABLE IF EXISTS buddy_links;
DROP TABLE IF EXISTS members;
