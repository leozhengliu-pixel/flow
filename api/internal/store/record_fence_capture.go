package store

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
)

// Only these cold collections may be fenced as a whole. Both capture modes
// and the fence use this list. Hot collections always need individual keys.
var fenceableFields = []string{"teams", "users", "states", "labels", "workspaceSettings", "teamSettings", "projectStatuses"}

// Capture projections use the original column order. Writers take locks by key.
var orderedFenceableFields = slices.Sorted(slices.Values(fenceableFields))

func metadataFieldVersionSchema(key string) string {
	return "CREATE TABLE IF NOT EXISTS metadata_field_versions(workspace_key " + key + " NOT NULL,field " + key + " NOT NULL,version BIGINT NOT NULL,PRIMARY KEY(workspace_key,field))"
}

func metadataFieldVersionTrigger(dialect, event, row string) string {
	bump := func(alias, condition string) string {
		field := alias + ".field"
		if dialect == "mysql" {
			field = "CAST(" + field + " AS BINARY)"
		}
		return rewriteSQL("INSERT INTO metadata_field_versions(workspace_key,field,version) SELECT "+alias+".workspace_key,"+alias+".field,1 WHERE "+field+" IN ('"+strings.Join(fenceableFields, "','")+"')"+condition+" ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version+1", dialect) + ";"
	}
	body := bump(row, "")
	if event == "UPDATE" {
		// A workspace rename moves the counters before the canonical rows.
		// Do not recreate counters under the retired key.
		body += bump("OLD", " AND OLD.workspace_key=NEW.workspace_key AND ("+journalColumnsChanged(dialect, "field")+")")
	}
	return body
}

func (effects *captureEffects) bumpField(row captureRow) {
	if !slices.Contains(fenceableFields, row.field) {
		return
	}
	if effects.fieldBumps == nil {
		effects.fieldBumps = make(map[[2]string]int)
	}
	effects.fieldBumps[[2]string{row.workspace, row.field}]++
}

func (tx *sqlTx) applyFieldBumps(ctx context.Context, bumps map[[2]string]int) error {
	if len(bumps) == 0 {
		return nil
	}
	keys := slices.SortedFunc(maps.Keys(bumps), func(a, b [2]string) int {
		return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
	})
	for part := range slices.Chunk(keys, 200) {
		args := make([]any, 0, 3*len(part))
		for _, key := range part {
			args = append(args, key[0], key[1], bumps[key])
		}
		query := "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?),", len(part)), ",") + " ON DUPLICATE KEY UPDATE version=version+VALUES(version)"
		if err := tx.captureExec(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

// A legacy inline value or a switch between inline and split storage changes
// what a collection reader sees even without a canonical record write.
func metadataRootFieldSQL(dialect, data, field string) string {
	return journalPolicyJSON(dialect, data, field, metadataCollectionsKey+"."+field)
}

func metadataRootVersionTrigger(dialect, event string) string {
	const insert = "INSERT INTO metadata_field_versions(workspace_key,field,version) "
	const bump = " ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version+1"
	if event == "INSERT" {
		return rewriteSQL(insert+"VALUES(NEW.workspace_key,'"+strings.Join(orderedFenceableFields, "',1),(NEW.workspace_key,'")+"',1)"+bump, dialect) + ";"
	}
	if dialect == "sqlite" {
		// LIMIT keeps the roots out of the field loop. Strict validation
		// populates SQLite's statement cache for jsonb and excludes JSON5.
		root := func(row string) string {
			text := "CAST(" + row + ".data AS TEXT)"
			return "CASE WHEN json_valid(" + text + ") THEN jsonb(" + text + ") END"
		}
		// Keep the raw fallback and pass both extractions straight to
		// json_array so a JSON array stays distinct from a quoted array.
		value := func(doc, row string) string {
			return "CASE WHEN " + doc + " IS NULL THEN CAST(" + row + ".data AS TEXT) ELSE " +
				"json_array(json_extract(" + doc + ",'$.'||f.value),json_extract(" + doc + ",'$." + metadataCollectionsKey + ".'||f.value)) END"
		}
		return insert + "SELECT NEW.workspace_key,f.value,1 FROM (SELECT " +
			root("OLD") + " AS prior," + root("NEW") + " AS current_doc " +
			"WHERE CAST(OLD.data AS TEXT) IS NOT CAST(NEW.data AS TEXT) LIMIT 1) AS r " +
			`CROSS JOIN json_each('["` + strings.Join(orderedFenceableFields, `","`) + `"]') AS f WHERE ` +
			journalPolicyDistinct(dialect, value("r.prior", "OLD"), value("r.current_doc", "NEW")) +
			" ORDER BY f.key" + bump + ";"
	}
	if dialect == "postgres" {
		// Do the potentially large bytea conversions once per root.
		var changes []string
		for _, field := range orderedFenceableFields {
			value := func(doc string) string {
				return "jsonb_build_array(" + journalPostgresPolicyExtract(doc, field) + "," + journalPostgresPolicyExtract(doc, metadataCollectionsKey+"."+field) + ")"
			}
			changes = append(changes, "('"+field+"',"+journalPolicyDistinct(dialect, value("roots.prior"), value("roots.current_doc"))+")")
		}
		return "WITH roots AS MATERIALIZED (SELECT flow_utf8(OLD.data)::jsonb AS prior,flow_utf8(NEW.data)::jsonb AS current_doc) " +
			insert + "SELECT NEW.workspace_key,f.name,1 FROM roots CROSS JOIN LATERAL (VALUES " + strings.Join(changes, ",") + ") AS f(name,changed) WHERE f.changed ORDER BY f.name COLLATE \"C\"" + bump + ";"
	}
	// Keep large roots in trigger locals. JSON_VALID checks syntax but
	// returns no document, so parse valid text once into native JSON.
	// Only the seven field names enter the sort, in lockFieldVersions order.
	root := func(name, row string) string {
		return "DECLARE " + name + "_text LONGTEXT CHARACTER SET utf8mb4 DEFAULT CONVERT(" + row + ".data USING utf8mb4);" +
			"DECLARE " + name + "_valid BOOL DEFAULT JSON_VALID(" + name + "_text);" +
			"DECLARE " + name + " JSON;"
	}
	// A valid text root can exceed the binary packet, value or key limit.
	// Handle only those storage errors, and only while filling the local.
	parse := func(name string) string {
		return "BEGIN DECLARE CONTINUE HANDLER FOR 1301,3150,3151 SET " + name + "=NULL;" +
			"IF " + name + "_valid THEN SET " + name + "=CAST(" + name + "_text AS JSON); END IF; END;"
	}
	pair := func(doc string) string {
		return "CAST(json_array(JSON_EXTRACT(" + doc + ",CONCAT('$.',f.name)),JSON_EXTRACT(" + doc + ",CONCAT('$." + metadataCollectionsKey + ".',f.name))) AS BINARY)"
	}
	value := func(name, row string) string {
		return "CASE WHEN " + name + "_valid THEN IF(" + name + " IS NULL," + pair(name+"_text") + "," + pair(name) + ") ELSE " + row + ".data END"
	}
	fields := "(SELECT '" + strings.Join(fenceableFields, "' AS name UNION ALL SELECT '") + "' AS name) AS f"
	changed := journalPolicyDistinct(dialect, value("flow_prior", "OLD"), value("flow_current", "NEW"))
	return "BEGIN " + root("flow_prior", "OLD") + root("flow_current", "NEW") +
		parse("flow_prior") + parse("flow_current") +
		rewriteSQL(insert+"SELECT NEW.workspace_key,f.name,1 FROM "+fields+" WHERE "+changed+" ORDER BY CAST(f.name AS BINARY)"+bump, dialect) + "; END;"
}

// Repair can change the canonical key set without another trigger firing.
func (tx *sqlTx) invalidateFieldVersions(ctx context.Context, filter string, args []any) error {
	fields := "(SELECT '" + strings.Join(orderedFenceableFields, "' AS name UNION ALL SELECT '") + "' AS name) AS f"
	order := rowLockOrder(tx.dialect, "workspace_key,f.name")
	if tx.dialect == "mysql" {
		order = "workspace_key,CAST(f.name AS BINARY)"
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) SELECT workspace_key,f.name,1 FROM workspace_states CROSS JOIN "+fields+" WHERE "+filter+" ORDER BY "+order+" ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version+1", args...)
	return err
}
