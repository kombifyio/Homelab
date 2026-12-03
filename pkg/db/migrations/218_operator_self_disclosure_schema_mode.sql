-- Release 1a expands the backend; Release 1b takes the exclusive advisory
-- lock 684022179318218 before flipping this singleton and rewriting profiles.
CREATE TABLE IF NOT EXISTS operator_self_disclosure_schema_mode (
    id BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),
    write_v2 BOOLEAN NOT NULL DEFAULT false
);

INSERT INTO operator_self_disclosure_schema_mode (id, write_v2)
VALUES (true, false) ON CONFLICT (id) DO NOTHING;

DO $self_disclosure_mode_grants$
DECLARE
    application_role text;
BEGIN
    FOREACH application_role IN ARRAY ARRAY[
        'techstack_application', 'homelab_application',
        'techstack_runtime_system', 'homelab_runtime_system'
    ] LOOP
        IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = application_role) THEN
            EXECUTE pg_catalog.format(
                'GRANT SELECT ON TABLE %I.operator_self_disclosure_schema_mode TO %I',
                pg_catalog.current_schema(), application_role
            );
        END IF;
    END LOOP;
END
$self_disclosure_mode_grants$;
