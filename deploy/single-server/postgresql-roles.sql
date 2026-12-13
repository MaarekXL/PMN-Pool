\set ON_ERROR_STOP on
BEGIN;
DO $roles$
DECLARE
    name text;
BEGIN
    IF current_database() <> 'pmn' THEN
        RAISE EXCEPTION 'Run this profile in the dedicated pmn database';
    END IF;
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'pmn_schema') THEN
        CREATE ROLE pmn_schema NOLOGIN NOINHERIT;
    END IF;
    FOREACH name IN ARRAY ARRAY['pmn_runtime', 'pmn_planner', 'pmn_operator', 'pmn_retention'] LOOP
        IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = name) THEN
            EXECUTE format('CREATE ROLE %I LOGIN NOINHERIT', name);
        END IF;
    END LOOP;
    IF EXISTS (
        SELECT FROM pg_roles r
        WHERE rolname IN ('pmn_schema', 'pmn_runtime', 'pmn_planner', 'pmn_operator', 'pmn_retention')
          AND (rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls
               OR (rolcanlogin <> (rolname <> 'pmn_schema'))
               OR EXISTS (SELECT FROM pg_auth_members m WHERE m.member = r.oid))
    ) THEN
        RAISE EXCEPTION 'A PMN role already has incompatible privileges';
    END IF;
END
$roles$;
REVOKE ALL ON DATABASE pmn FROM PUBLIC;
GRANT CONNECT ON DATABASE pmn TO pmn_runtime, pmn_planner, pmn_operator, pmn_retention;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA IF NOT EXISTS pmn AUTHORIZATION pmn_schema;
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_namespace WHERE nspname = 'pmn' AND nspowner = 'pmn_schema'::regrole) THEN
        RAISE EXCEPTION 'The pmn schema must be owned by pmn_schema';
    END IF;
END
$$;
REVOKE ALL ON SCHEMA pmn FROM PUBLIC;
GRANT USAGE ON SCHEMA pmn TO pmn_runtime, pmn_planner, pmn_operator, pmn_retention;
ALTER ROLE pmn_runtime IN DATABASE pmn SET search_path = pmn;
ALTER ROLE pmn_planner IN DATABASE pmn SET search_path = pmn;
ALTER ROLE pmn_operator IN DATABASE pmn SET search_path = pmn;
ALTER ROLE pmn_retention IN DATABASE pmn SET search_path = pmn;
COMMIT;
