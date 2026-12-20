-- 打招呼(GreetBuddy;招呼按编号去重 + 谁给谁打过招呼)。和 db/schema/buddies.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS buddy_greetings (
    greeting_id TEXT        NOT NULL PRIMARY KEY CHECK (length(greeting_id) BETWEEN 1 AND 64),
    member_id   TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 64),
    buddy_id    TEXT        NOT NULL CHECK (length(buddy_id) BETWEEN 1 AND 64),
    sent_at     TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS buddy_greet_pairs (
    member_id   TEXT        NOT NULL CHECK (length(member_id) BETWEEN 1 AND 64),
    buddy_id    TEXT        NOT NULL CHECK (length(buddy_id) BETWEEN 1 AND 64),
    first_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (member_id, buddy_id)
);

-- +goose Down
DROP TABLE IF EXISTS buddy_greet_pairs;
DROP TABLE IF EXISTS buddy_greetings;
