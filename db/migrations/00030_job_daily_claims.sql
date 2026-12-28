-- 手动执行的登记和每天的次数(ClaimDailyRun)。和 db/schema/runs.sql 相同。

-- +goose Up
CREATE TABLE IF NOT EXISTS job_daily_claims (
    claim_id   TEXT        PRIMARY KEY CHECK (length(claim_id) BETWEEN 8 AND 64),
    job_type   TEXT        NOT NULL CHECK (length(job_type) BETWEEN 1 AND 64),
    day        DATE        NOT NULL,        -- 登记的那一天(领域的时区)
    claimed_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS job_daily_counts (
    job_type   TEXT        NOT NULL CHECK (length(job_type) BETWEEN 1 AND 64),
    day        DATE        NOT NULL,
    n          INTEGER     NOT NULL DEFAULT 0 CHECK (n >= 0 AND n <= 5),        -- 每天最多 5 次(ClaimDailyRun 的条件;数据库兜底)
    PRIMARY KEY (job_type, day)
);

-- +goose Down
DROP TABLE IF EXISTS job_daily_counts;
DROP TABLE IF EXISTS job_daily_claims;
