package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// Use the same resources projection as postgresProjectMatch. Resource IDs
// match across all types, independently of the display URL. Hash a length
// framed workspace and the exact ID bytes so even long IDs fit in GIN.
// The two 33-byte keys distinguish unreadable data from broad SQL
// candidates. Rebuild after changing max_stack_depth, which affects the
// parser's program_limit_exceeded boundary.
const projectLinkSource = `
DECLARE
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
	RETURN ARRAY[decode('00','hex') || sha256(convert_to(workspace,'UTF8'))];
END
`

const projectLinkFunction = `CREATE FUNCTION flow_project_resource_keys(workspace text, body bytea)
	RETURNS bytea[] IMMUTABLE STRICT LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp COST 1000 AS $$` + projectLinkSource + `$$`

// CREATE INDEX always takes the index schema from the qualified table.
const projectLinkGIN = `CREATE INDEX CONCURRENTLY project_resource_gin ON workspace_metadata_records
	USING gin (flow_project_resource_keys(workspace_key,data)) WITH (fastupdate=off) WHERE (field || '')='projects'`

type projectLinkVersion struct {
	schema, decoder string // quoted schema names from the catalog
	number          int
}

func (v projectLinkVersion) suffix() string {
	if v.number == 1 {
		return "_v1"
	}
	return "_v1_" + strconv.Itoa(v.number)
}

func (v projectLinkVersion) sql(template string) string {
	return strings.NewReplacer(
		"workspace_metadata_records", v.schema+".workspace_metadata_records",
		"flow_project_resource_keys", v.schema+".flow_project_resource_keys"+v.suffix(),
		"project_resource_gin", "project_resource_gin"+v.suffix(),
		"flow_utf8(", v.decoder+".flow_utf8(",
	).Replace(template)
}

// Check every build of this version, including interrupted builds. Never
// replace a function under an existing expression index or running server.
func (s *SQLiteStore) projectLinkCatalog(ctx context.Context) (latest, ready projectLinkVersion, createFunction bool, invalid []string, err error) {
	rows, err := s.db.DB.QueryContext(ctx, `WITH target AS (
		SELECT r.oid,r.relnamespace,r.relowner,quote_ident(n.nspname) AS ns
		FROM pg_catalog.pg_class r JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
		WHERE r.oid='workspace_metadata_records'::regclass
	), builds AS (
		SELECT 1 AS num
		UNION SELECT substring(c.relname FROM '^project_resource_gin_v1_([1-9][0-9]{0,8})$')::int FROM target t JOIN pg_catalog.pg_class c ON c.relnamespace=t.relnamespace
		UNION SELECT substring(p.proname FROM '^flow_project_resource_keys_v1_([1-9][0-9]{0,8})$')::int FROM target t JOIN pg_catalog.pg_proc p ON p.pronamespace=t.relnamespace
	), versions AS (
		SELECT num,CASE WHEN num=1 THEN '_v1' ELSE '_v1_'||num END AS suffix FROM builds WHERE num IS NOT NULL
	)
	SELECT t.ns,quote_ident(decoder.nspname),v.num,f.oid IS NULL,idx.oid IS NULL,
		t.relowner=current_user::regrole,
		coalesce(f.proowner<>t.relowner OR NOT has_function_privilege(f.oid,'EXECUTE'),false)
			OR coalesce(idx.relowner<>t.relowner,false),
		COALESCE(f.prosrc=$1 AND f.provolatile='i' AND f.proisstrict AND f.procost=1000
			AND f.prorettype='bytea[]'::regtype AND NOT f.proretset AND NOT f.prosecdef
			AND f.proconfig=ARRAY['search_path=pg_catalog, pg_temp']
			AND f.prolang=(SELECT oid FROM pg_catalog.pg_language WHERE lanname='plpgsql'),false),
		COALESCE(NOT i.indisvalid,false),
		COALESCE(i.indisvalid AND i.indisready AND i.indislive AND i.indnatts=1
			AND am.amname='gin' AND op.opcnamespace='pg_catalog'::regnamespace AND op.opcdefault AND op.opcname='array_ops'
			AND idx.reloptions=ARRAY['fastupdate=off']
			AND replace(pg_get_expr(i.indexprs,i.indrelid),t.ns||'.','') IN (f.proname||'((workspace_key)::text, data)',f.proname||'(workspace_key, data)')
			AND pg_get_expr(i.indpred,i.indrelid)=$pred$(((field)::text || ''::text) = 'projects'::text)$pred$
			AND EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_class'::regclass AND d.objid=i.indexrelid
				AND d.refclassid='pg_proc'::regclass AND d.refobjid=f.oid),false)
	FROM target t CROSS JOIN versions v
	JOIN pg_catalog.pg_proc u ON u.oid=coalesce(to_regprocedure(t.ns||'.flow_utf8(bytea)'),to_regprocedure('flow_utf8(bytea)'))
	JOIN pg_catalog.pg_namespace decoder ON decoder.oid=u.pronamespace
	LEFT JOIN pg_catalog.pg_proc f ON f.oid=to_regprocedure(t.ns||'.flow_project_resource_keys'||v.suffix||'(text,bytea)')
	LEFT JOIN pg_catalog.pg_class idx ON idx.relname='project_resource_gin'||v.suffix AND idx.relnamespace=t.relnamespace
	LEFT JOIN pg_catalog.pg_index i ON i.indexrelid=idx.oid AND i.indrelid=t.oid
	LEFT JOIN pg_catalog.pg_am am ON am.oid=idx.relam
	LEFT JOIN pg_catalog.pg_opclass op ON op.oid=i.indclass[0]
	ORDER BY v.num`, projectLinkSource)
	if err != nil {
		return
	}
	defer rows.Close()
	var owner, blocked bool
	for rows.Next() {
		var v projectLinkVersion
		var noFunction, noIndex, restricted, function, broken, valid bool
		if err = rows.Scan(&v.schema, &v.decoder, &v.number, &noFunction, &noIndex, &owner, &restricted, &function, &broken, &valid); err != nil {
			return
		}
		if restricted {
			blocked = true
			continue
		}
		if broken {
			invalid = append(invalid, v.schema+".project_resource_gin"+v.suffix())
		}
		if function && valid {
			ready = v
		}
		latest = v
		createFunction = noFunction
		if (!noIndex && !broken) || (!noFunction && !function) {
			latest.number++
			createFunction = true
		}
	}
	if err = rows.Err(); err == nil && (!owner || blocked) {
		invalid = nil
		if ready.schema == "" {
			err = errors.New("project link installation requires matching ownership and execution rights")
		}
	}
	return
}

// The startup lock spans the autocommit statements. Limit the entire
// attempt, including cleanup, independently of the rest of startup.
func (s *SQLiteStore) ensureProjectLinkIndex(ctx context.Context) error {
	if s.dialect != "postgres" {
		return nil
	}
	attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	query, err := s.installProjectLinkIndex(attempt)
	if err != nil {
		slog.WarnContext(ctx, "PostgreSQL project link index maintenance incomplete", "using_index", query != "", "error", err)
	}
	s.db.projectLinkQuery = query
	return ctx.Err()
}

func (s *SQLiteStore) installProjectLinkIndex(ctx context.Context) (string, error) {
	next, ready, create, invalid, err := s.projectLinkCatalog(ctx)
	if err != nil {
		return "", err
	}
	query := ""
	if ready.schema != "" {
		query = ready.sql(postgresProjectLookup)
	}
	// Bound the backend's lock waits too, even if the client disconnects.
	// Keep any shorter session timeout and restore the pool connection.
	exec := func(q string) error {
		conn, err := s.db.DB.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		var old int64
		if err := conn.QueryRowContext(ctx, "SELECT setting::bigint FROM pg_catalog.pg_settings WHERE name='statement_timeout'").Scan(&old); err != nil {
			return err
		}
		deadline, _ := ctx.Deadline()
		left := max(1, time.Until(deadline).Milliseconds())
		if old == 0 || old > left {
			defer func() {
				if _, err := conn.ExecContext(ctx, "SET statement_timeout="+strconv.FormatInt(old, 10)); err != nil {
					_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				}
			}()
			if _, err := conn.ExecContext(ctx, "SET statement_timeout="+strconv.FormatInt(left, 10)); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(ctx, q)
		return err
	}
	// Only indisvalid=false entries are removed. A reader can use a
	// verified version independently of cleanup of an interrupted build.
	for _, name := range invalid {
		if err := exec("DROP INDEX CONCURRENTLY " + name); err != nil {
			return query, err
		}
	}
	if query != "" {
		return query, nil
	}
	if create {
		if err := exec(next.sql(projectLinkFunction)); err != nil {
			return "", err
		}
	}
	if err := exec(next.sql(projectLinkGIN)); err != nil {
		return "", err
	}
	_, ready, _, _, err = s.projectLinkCatalog(ctx)
	if err != nil || ready != next {
		if err == nil {
			err = errors.New("project link index could not be verified")
		}
		// CREATE succeeded under the startup lock. Only undo this build.
		drop := exec("DROP INDEX CONCURRENTLY " + next.schema + ".project_resource_gin" + next.suffix())
		if drop == nil && create {
			drop = exec(next.sql("DROP FUNCTION flow_project_resource_keys(text,bytea)"))
		}
		return "", errors.Join(err, drop)
	}
	if err := exec(next.sql("ANALYZE workspace_metadata_records")); err != nil {
		return "", err
	}
	return ready.sql(postgresProjectLookup), nil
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
