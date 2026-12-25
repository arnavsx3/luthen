CREATE TABLE user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);

CREATE TABLE profiles (
  user_id    uuid PRIMARY KEY,
  email      text NOT NULL,
  full_name  text NOT NULL,
  bio        text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
