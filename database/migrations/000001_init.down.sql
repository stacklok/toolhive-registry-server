-- Create first set of DB tables

DROP TABLE IF EXISTS mcp_server_icon;
DROP TABLE IF EXISTS mcp_server_remote;
DROP TABLE IF EXISTS mcp_server_package;
DROP TABLE IF EXISTS latest_server_version;
DROP TABLE IF EXISTS registry_sync;
DROP TABLE IF EXISTS mcp_server;
DROP TABLE IF EXISTS registry;

DROP TYPE IF EXISTS sync_status;
DROP TYPE IF EXISTS registry_type;
DROP TYPE IF EXISTS transport;
DROP TYPE IF EXISTS remote_transport;
DROP TYPE IF EXISTS icon_theme;

-- Revoke the privileges the up migration granted in the schema it ran in
-- (current_schema(): public by default, or the configured database.schema).
DO $$
DECLARE
    target_schema TEXT := current_schema();
BEGIN
    EXECUTE format('REVOKE SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I FROM toolhive_registry_server', target_schema);
    EXECUTE format('REVOKE USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I FROM toolhive_registry_server', target_schema);
    EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM toolhive_registry_server', target_schema);
    EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I REVOKE USAGE, SELECT ON SEQUENCES FROM toolhive_registry_server', target_schema);
    EXECUTE format('REVOKE USAGE ON SCHEMA %I FROM toolhive_registry_server', target_schema);
END
$$;

DROP ROLE IF EXISTS toolhive_registry_server;
