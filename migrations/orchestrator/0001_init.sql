CREATE TABLE deletion_requests (
  request_id      uuid PRIMARY KEY,
  idempotency_key text NOT NULL UNIQUE,
  user_id         uuid NOT NULL,
  tombstone_epoch bigint,
  status          text NOT NULL CHECK (status IN ('pending', 'running', 'completed', 'failed')),
  last_error      text,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  completed_at    timestamptz
);

CREATE UNIQUE INDEX deletion_requests_one_active_per_user
  ON deletion_requests (user_id) WHERE status IN ('pending', 'running');

CREATE TABLE deletion_steps (
  request_id      uuid NOT NULL REFERENCES deletion_requests(request_id) ON DELETE CASCADE,
  step_name       text NOT NULL,
  position        int NOT NULL,
  status          text NOT NULL CHECK (status IN ('pending', 'running', 'done', 'failed')),
  attempts        int NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  lease_until     timestamptz,
  last_error      text,
  started_at      timestamptz,
  finished_at     timestamptz,
  PRIMARY KEY (request_id, step_name),
  UNIQUE (request_id, position)
);

CREATE TABLE evidence_reports (
  request_id uuid PRIMARY KEY REFERENCES deletion_requests(request_id) ON DELETE CASCADE,
  envelope   bytea NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
