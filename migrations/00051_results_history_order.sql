-- +goose NO TRANSACTION
-- +goose Up
-- JOOST-272: support descending history pagination, including the ID tie-breaker.
-- Build without holding the write-blocking SHARE lock for the duration of the scan.
-- A failed build can leave an invalid index; a failed journal write can leave
-- a valid index. Rename only a stale index so it can be dropped concurrently.
-- +goose StatementBegin
DO $$
DECLARE
    main_oid regclass := to_regclass('public.results_ts_id_idx');
    retry_oid regclass := to_regclass('public.results_ts_id_idx_retry');
    index_oid regclass;
    existing pg_index%ROWTYPE;
BEGIN
    -- Check the retry name first so a collision leaves both objects untouched.
    FOREACH index_oid IN ARRAY ARRAY[retry_oid, main_oid] LOOP
        IF index_oid IS NULL THEN
            CONTINUE;
        END IF;
        SELECT * INTO existing FROM pg_index WHERE indexrelid = index_oid;
        IF NOT FOUND OR existing.indrelid <> 'public.results'::regclass
            OR existing.indisunique OR existing.indisexclusion
            OR existing.indpred IS NOT NULL OR existing.indexprs IS NOT NULL
            OR pg_get_indexdef(index_oid) NOT LIKE '% USING btree (ts DESC NULLS LAST, id DESC)' THEN
            RAISE EXCEPTION '% is not the history index on public.results', index_oid;
        END IF;
        IF index_oid = main_oid AND NOT (existing.indisvalid AND existing.indisready AND existing.indislive) THEN
            IF retry_oid IS NOT NULL THEN
                RAISE EXCEPTION 'history index recovery found both an invalid index and a retry index';
            END IF;
            ALTER INDEX public.results_ts_id_idx RENAME TO results_ts_id_idx_retry;
        END IF;
    END LOOP;
END;
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS public.results_ts_id_idx_retry;
CREATE INDEX CONCURRENTLY IF NOT EXISTS results_ts_id_idx ON public.results (ts DESC NULLS LAST, id DESC);

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
    index_oid regclass := to_regclass('public.results_ts_id_idx');
BEGIN
    IF index_oid IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = index_oid
            AND indrelid = 'public.results'::regclass
            AND NOT indisunique AND NOT indisexclusion
            AND indpred IS NULL AND indexprs IS NULL
            AND pg_get_indexdef(indexrelid) LIKE '% USING btree (ts DESC NULLS LAST, id DESC)'
    ) THEN
        RAISE EXCEPTION '% is not the history index on public.results', index_oid;
    END IF;
END;
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS public.results_ts_id_idx;
