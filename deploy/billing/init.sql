-- Runs once in the dedicated database. Keep the superuser out of the gateway.
\set ON_ERROR_STOP on
\set ledger_password `cat /run/secrets/ledger-password`
CREATE ROLE magpie LOGIN PASSWORD :'ledger_password';
GRANT CONNECT, CREATE ON DATABASE magpie TO magpie;
