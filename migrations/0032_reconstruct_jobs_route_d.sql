DO $$
DECLARE
    con_name text;
BEGIN
    FOR con_name IN
        SELECT c.conname
        FROM pg_constraint c
        JOIN pg_class t ON t.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'studio'
          AND t.relname = 'world_reconstruct_jobs'
          AND c.contype = 'c'
          AND c.conkey = ARRAY[(SELECT attnum FROM pg_attribute
              WHERE attrelid = t.oid AND attname = 'route')]::smallint[]
          AND c.conname = 'world_reconstruct_jobs_route_check'
    LOOP
        EXECUTE format('ALTER TABLE studio.world_reconstruct_jobs DROP CONSTRAINT %I', con_name);
    END LOOP;
    ALTER TABLE studio.world_reconstruct_jobs
        ADD CONSTRAINT world_reconstruct_jobs_route_check
        CHECK (route IN ('route_a','route_b','route_c','route_d'));
END $$;
