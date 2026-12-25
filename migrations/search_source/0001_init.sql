CREATE TABLE user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);

CREATE TABLE documents (
  user_id    uuid NOT NULL,
  doc_id     uuid NOT NULL,
  title      text NOT NULL,
  body       text NOT NULL,
  version    bigint NOT NULL DEFAULT 1,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, doc_id)
);

CREATE TABLE outbox (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  user_id      uuid NOT NULL,
  doc_id       uuid,
  op           text NOT NULL CHECK (op IN ('upsert', 'evict')),
  epoch        bigint NOT NULL DEFAULT 0,
  created_at   timestamptz NOT NULL DEFAULT now(),
  processed_at timestamptz,
  last_error   text,
  CHECK ((op = 'upsert' AND doc_id IS NOT NULL)
      OR (op = 'evict' AND doc_id IS NULL))
);

CREATE INDEX outbox_pending_idx ON outbox (id) WHERE processed_at IS NULL;

-- Makes erase retries enqueue at most one evict event per user/epoch.
CREATE UNIQUE INDEX outbox_evict_once_idx
  ON outbox (user_id, epoch) WHERE op = 'evict';
