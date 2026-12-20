-- 平台管理的 DB 结构(人工维护,AI 不可修改)
-- 地点(敏感的输入的样例: docs/design/g6-sensitive-inputs.md)。坐标 = 百万分之一度的整数

CREATE TABLE IF NOT EXISTS spots (
    spot_id  TEXT    NOT NULL PRIMARY KEY CHECK (length(spot_id) BETWEEN 1 AND 16),
    lat_e6   INTEGER NOT NULL CHECK (lat_e6 BETWEEN -90000000 AND 90000000),
    lng_e6   INTEGER NOT NULL CHECK (lng_e6 BETWEEN -180000000 AND 180000000),
    radius_m INTEGER NOT NULL DEFAULT 200 CHECK (radius_m BETWEEN 50 AND 1000)
);
