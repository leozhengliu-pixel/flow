package store

import (
	"context"
	"errors"
	"log/slog"
)

// Use the same resources projection as postgresProjectMatch. Resource IDs
// match across all types, independently of the display URL. Hash a length
// framed workspace and the exact ID bytes so even long IDs fit in GIN.
// The two 33-byte keys distinguish unreadable data from broad SQL
// candidates. Rebuild after changing max_stack_depth, which affects the
// parser's program_limit_exceeded boundary.
const projectLinkSource = `
DECLARE
	fallback bytea[] := ARRAY[decode('00','hex') || sha256(convert_to(workspace,'UTF8'))];
	res jsonb;
BEGIN
	res := convert_from(body,'UTF8')::jsonb -> 'resources';
	IF jsonb_typeof(res) = 'string' THEN
		res := (res #>> '{}')::jsonb;
	END IF;
	IF res IS NULL OR jsonb_typeof(res) <> 'array' THEN
		RETURN '{}'::bytea[];
	END IF;
	IF jsonb_array_length(res) > 4096 THEN
		RETURN ARRAY[decode('01','hex') || sha256(convert_to(workspace,'UTF8'))];
	END IF;
	RETURN ARRAY(
		SELECT DISTINCT sha256(convert_to(octet_length(workspace)::text || ':' || workspace || (item->>'id'),'UTF8'))
		FROM jsonb_array_elements(res) item
		WHERE jsonb_typeof(item->'id') = 'string'
		ORDER BY 1
	);
EXCEPTION WHEN data_exception OR program_limit_exceeded THEN
	RETURN fallback;
END
`

const projectLinkFunction = `CREATE OR REPLACE FUNCTION flow_project_resource_keys(workspace text, body bytea)
	RETURNS bytea[] IMMUTABLE STRICT LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp COST 1000 AS $$` + projectLinkSource + `$$`

const projectLinkGIN = `CREATE INDEX CONCURRENTLY project_resource_gin ON workspace_metadata_records
	USING gin (flow_project_resource_keys(workspace_key,data)) WITH (fastupdate=off) WHERE (field || '')='projects'`

type projectLinkCatalog struct {
	function, callable, present, valid bool
}

// Read the definitions on every open, including after a restore. Replacing
// the function alone would leave old expression results in a valid index.
func (s *SQLiteStore) projectLinkCatalog(ctx context.Context) (projectLinkCatalog, error) {
	var c projectLinkCatalog
	err := s.db.QueryRowContext(ctx, `SELECT
		COALESCE(f.prosrc=$1 AND f.provolatile='i' AND f.proisstrict AND f.procost=1000
			AND f.prorettype='bytea[]'::regtype AND NOT f.proretset AND NOT f.prosecdef
			AND f.proconfig=ARRAY['search_path=pg_catalog, pg_temp']
			AND f.prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql'),false),
		COALESCE(has_function_privilege(f.oid,'EXECUTE'),false),
		i.indexrelid IS NOT NULL,
		COALESCE(i.indisvalid AND i.indisready AND i.indislive AND i.indnatts=1
			AND am.amname='gin' AND op.opcnamespace='pg_catalog'::regnamespace AND op.opcdefault AND op.opcname='array_ops'
			AND idx.reloptions=ARRAY['fastupdate=off']
			AND pg_get_expr(i.indexprs,i.indrelid) IN ('flow_project_resource_keys((workspace_key)::text, data)','flow_project_resource_keys(workspace_key, data)')
			AND pg_get_expr(i.indpred,i.indrelid)=$pred$(((field)::text || ''::text) = 'projects'::text)$pred$
			AND EXISTS (SELECT FROM pg_depend d WHERE d.classid='pg_class'::regclass AND d.objid=i.indexrelid
				AND d.refclassid='pg_proc'::regclass AND d.refobjid=f.oid),false)
	FROM pg_class r
	LEFT JOIN pg_proc f ON f.oid=to_regprocedure('flow_project_resource_keys(text,bytea)') AND f.pronamespace=r.relnamespace
	LEFT JOIN pg_class idx ON idx.relname='project_resource_gin' AND idx.relnamespace=r.relnamespace
	LEFT JOIN pg_index i ON i.indexrelid=idx.oid AND i.indrelid=r.oid
	LEFT JOIN pg_am am ON am.oid=idx.relam
	LEFT JOIN pg_opclass op ON op.oid=i.indclass[0]
	WHERE r.oid='workspace_metadata_records'::regclass`, projectLinkSource).Scan(&c.function, &c.callable, &c.present, &c.valid)
	return c, err
}

// The startup lock is held across the autocommit statements. A failed
// concurrent build remains visible to the next startup with indisvalid=false.
func (s *SQLiteStore) ensureProjectLinkIndex(ctx context.Context) error {
	if s.dialect != "postgres" {
		return nil
	}
	ready, err := s.installProjectLinkIndex(ctx)
	s.db.projectLinkIndex = ready
	var state interface{ SQLState() string }
	if errors.As(err, &state) && state.SQLState() == "42501" {
		slog.WarnContext(ctx, "PostgreSQL project link index unavailable, using project scan", "error", err)
		return nil
	}
	return err
}

func (s *SQLiteStore) installProjectLinkIndex(ctx context.Context) (bool, error) {
	c, err := s.projectLinkCatalog(ctx)
	if err != nil {
		return false, err
	}
	if c.function && c.valid {
		return c.callable, nil
	}
	if c.present {
		if _, err := s.db.ExecContext(ctx, "DROP INDEX CONCURRENTLY project_resource_gin"); err != nil {
			return false, err
		}
	}
	if !c.function {
		if _, err := s.db.ExecContext(ctx, projectLinkFunction); err != nil {
			return false, err
		}
	}
	if _, err := s.db.ExecContext(ctx, projectLinkGIN); err != nil {
		return false, err
	}
	if _, err := s.db.ExecContext(ctx, "ANALYZE workspace_metadata_records"); err != nil {
		return false, err
	}
	c, err = s.projectLinkCatalog(ctx)
	if err != nil {
		return false, err
	}
	if !c.function || !c.valid {
		slog.WarnContext(ctx, "PostgreSQL project link index could not be verified, using project scan")
		return false, nil
	}
	return c.callable, nil
}

// Neither workspace nor field is a bare B-tree column in the candidate
// scan. The marker and document sets are disjoint. Probe them separately
// to identify Go rechecks without decoding every matching history twice.
// Only the outer query decides membership and order.
const projectLinkCandidateSource = ` FROM workspace_metadata_records p
	WHERE (p.workspace_key || '')=$1 AND (p.field || '')='projects'
	AND flow_project_resource_keys(p.workspace_key,p.data) && `

const postgresProjectLookup = `WITH candidates AS MATERIALIZED (
	SELECT workspace_key,field,record_key,data,false AS fallback` + projectLinkCandidateSource + `
	ARRAY[sha256(convert_to(octet_length($1::text)::text || ':' || $1::text || $2::text,'UTF8')),
		decode('01','hex') || sha256(convert_to($1::text,'UTF8'))]
	UNION ALL
	SELECT workspace_key,field,record_key,data,true AS fallback` + projectLinkCandidateSource + `
	ARRAY[decode('00','hex') || sha256(convert_to($1::text,'UTF8'))]
)
` + postgresProjectRows + `SELECT p.record_key,CASE WHEN p.fallback THEN p.data END AS raw FROM candidates p
WHERE p.workspace_key=$1 AND p.field='projects' AND CASE WHEN p.fallback THEN TRUE ELSE ` + postgresProjectMatch + ` END` + postgresProjectOrder
