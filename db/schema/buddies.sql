-- 平台管理的 DB 结构(人工维护,AI 不可修改)
-- 好友(双向的关系、数量上限、对方已注销的样例: docs/design/g4-pairs-limits.md)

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

-- 打招呼(GreetBuddy;验收样例: 第一个幂等新建是招呼、新建 的输出来自「谁给谁打过招呼」)。招呼按编号去重
CREATE TABLE IF NOT EXISTS buddy_greetings (
    greeting_id TEXT        NOT NULL PRIMARY KEY CHECK (length(greeting_id) BETWEEN 1 AND 64),
    member_id   TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 64),
    buddy_id    TEXT        NOT NULL CHECK (length(buddy_id) BETWEEN 1 AND 64),
    sent_at     TIMESTAMPTZ NOT NULL
);

-- 谁给谁打过招呼(第一次的时间)
CREATE TABLE IF NOT EXISTS buddy_greet_pairs (
    member_id   TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 64),
    buddy_id    TEXT        NOT NULL CHECK (length(buddy_id) BETWEEN 1 AND 64),
    first_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (member_id, buddy_id)
);
