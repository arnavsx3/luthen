#!/bin/sh
set -eu

POSTGRES_USER="${POSTGRES_USER:-postgres}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres \
  -v identity_pw="${IDENTITY_APP_PASSWORD:-luthen_identity_dev}" \
  -v profile_pw="${PROFILE_APP_PASSWORD:-luthen_profile_dev}" \
  -v orders_pw="${ORDERS_APP_PASSWORD:-luthen_orders_dev}" \
  -v search_source_pw="${SEARCH_SOURCE_APP_PASSWORD:-luthen_search_source_dev}" \
  -v search_index_pw="${SEARCH_INDEX_APP_PASSWORD:-luthen_search_index_dev}" \
  -v orchestrator_pw="${ORCHESTRATOR_APP_PASSWORD:-luthen_orchestrator_dev}" \
  -v keys_pw="${KEYS_APP_PASSWORD:-luthen_keys_dev}" <<'SQL'
CREATE ROLE identity_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'identity_pw';
CREATE ROLE profile_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'profile_pw';
CREATE ROLE orders_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'orders_pw';
CREATE ROLE search_source_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'search_source_pw';
CREATE ROLE search_index_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'search_index_pw';
CREATE ROLE orchestrator_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'orchestrator_pw';
CREATE ROLE keys_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'keys_pw';

CREATE DATABASE identity OWNER identity_app;
CREATE DATABASE profile OWNER profile_app;
CREATE DATABASE orders OWNER orders_app;
CREATE DATABASE search_source OWNER search_source_app;
CREATE DATABASE search_index OWNER search_index_app;
CREATE DATABASE orchestrator OWNER orchestrator_app;
CREATE DATABASE keys OWNER keys_app;

REVOKE ALL ON DATABASE identity FROM PUBLIC;
REVOKE ALL ON DATABASE profile FROM PUBLIC;
REVOKE ALL ON DATABASE orders FROM PUBLIC;
REVOKE ALL ON DATABASE search_source FROM PUBLIC;
REVOKE ALL ON DATABASE search_index FROM PUBLIC;
REVOKE ALL ON DATABASE orchestrator FROM PUBLIC;
REVOKE ALL ON DATABASE keys FROM PUBLIC;

GRANT CONNECT, TEMPORARY ON DATABASE identity TO identity_app;
GRANT CONNECT, TEMPORARY ON DATABASE profile TO profile_app;
GRANT CONNECT, TEMPORARY ON DATABASE orders TO orders_app;
GRANT CONNECT, TEMPORARY ON DATABASE search_source TO search_source_app;
GRANT CONNECT, TEMPORARY ON DATABASE search_index TO search_index_app;
GRANT CONNECT, TEMPORARY ON DATABASE orchestrator TO orchestrator_app;
GRANT CONNECT, TEMPORARY ON DATABASE keys TO keys_app;
SQL

for spec in \
  "identity:identity_app" \
  "profile:profile_app" \
  "orders:orders_app" \
  "search_source:search_source_app" \
  "search_index:search_index_app" \
  "orchestrator:orchestrator_app" \
  "keys:keys_app"; do
  db="${spec%%:*}"
  role="${spec##*:}"
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$db" <<SQL
ALTER SCHEMA public OWNER TO ${role};
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA public TO ${role};
REVOKE ALL ON DATABASE ${db} FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE ${db} TO ${role};
SQL
done
