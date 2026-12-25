CREATE TABLE user_keys (
  user_id     uuid NOT NULL,
  key_id      uuid NOT NULL,
  wrapped_dek bytea NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, key_id)
);
