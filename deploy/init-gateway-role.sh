#!/bin/sh
set -eu
if [ "${#POSTGRES_PASSWORD}" -lt 16 ] || [ "${#GRUMP_DB_APP_PASSWORD}" -lt 16 ] ||
   [ "$POSTGRES_PASSWORD" = "$GRUMP_DB_APP_PASSWORD" ]; then
  echo 'Signing requires two distinct private database passwords of at least 16 characters.' >&2
  exit 1
fi
for password in "$POSTGRES_PASSWORD" "$GRUMP_DB_APP_PASSWORD"; do
  case "$password" in
    local-demo-agent-token|local-demo-operator-token)
      echo 'Public demo credentials cannot be used as database passwords.' >&2
      exit 1 ;;
  esac
done
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<'SQL'
\getenv app_password GRUMP_DB_APP_PASSWORD
CREATE ROLE grump_gateway LOGIN PASSWORD :'app_password';
GRANT USAGE, CREATE ON SCHEMA public TO grump_gateway;
SQL
