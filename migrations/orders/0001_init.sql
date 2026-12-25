CREATE TABLE user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);

CREATE TABLE customers (
  user_id       uuid PRIMARY KEY,
  email         text,
  full_name     text,
  phone         text,
  anonymized_at timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE orders (
  id               uuid PRIMARY KEY,
  customer_id      uuid NOT NULL REFERENCES customers(user_id),
  amount_cents     bigint NOT NULL CHECK (amount_cents >= 0),
  currency         char(3) NOT NULL,
  status           text NOT NULL,
  shipping_name    text,
  shipping_address text,
  created_at       timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX orders_customer_idx ON orders (customer_id);
