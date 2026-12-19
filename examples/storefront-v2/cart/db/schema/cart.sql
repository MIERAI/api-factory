-- storefront v2 · cart (购物车). This service's own database: no other service reads or writes it.
-- The carts themselves are an aggregate (R7): the factory generates their table (zz_factory_aggregates.sql).
-- cart_prices: the price list the cart uses (whole yen; an aggregate's rules have no floats, A3). SetCartPrice writes it.
CREATE TABLE IF NOT EXISTS cart_prices (
    sku         TEXT        NOT NULL PRIMARY KEY CHECK (sku ~ '^[A-Z0-9-]{3,32}$'),
    price       BIGINT      NOT NULL CHECK (price >= 0),
    active      BOOLEAN     NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL
);
