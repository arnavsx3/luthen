CREATE TABLE derived_user_fence (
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
  version    bigint NOT NULL,
  updated_at timestamptz NOT NULL,
  PRIMARY KEY (user_id, doc_id)
);

CREATE INDEX documents_user_idx ON documents (user_id);
