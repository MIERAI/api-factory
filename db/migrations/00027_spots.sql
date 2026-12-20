-- 到访(敏感的输入的样例: docs/design/g6-sensitive-inputs.md)。地点表 = db/schema/spots.sql,聚合 visits = db/schema/zz_factory_aggregates.sql 的同名表。

-- +goose Up
CREATE TABLE IF NOT EXISTS spots (
    spot_id  TEXT    NOT NULL PRIMARY KEY CHECK (length(spot_id) BETWEEN 1 AND 16),
    lat_e6   INTEGER NOT NULL CHECK (lat_e6 BETWEEN -90000000 AND 90000000),
    lng_e6   INTEGER NOT NULL CHECK (lng_e6 BETWEEN -180000000 AND 180000000),
    radius_m INTEGER NOT NULL DEFAULT 200 CHECK (radius_m BETWEEN 50 AND 1000)
);

CREATE TABLE IF NOT EXISTS "visits" (  -- 聚合 visits
    "visitor_id" text PRIMARY KEY,
    state      JSONB       NOT NULL,
    version    BIGINT      NOT NULL,
    schema     INTEGER     NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS "visits";
DROP TABLE IF EXISTS spots;
