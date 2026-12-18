package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type joinStep struct {
	ParentCol   string
	ChildSchema string
	ChildTable  string
	ChildCol    string
}

type descendantPath struct {
	Schema string
	Table  string
	PK     string
	Role   audit.TableRole
	Steps  []joinStep
}

type dbQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func currentSchema(ctx context.Context, db dbQuerier) (string, error) {
	var schema string
	if err := db.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return "", fmt.Errorf("resolve current_schema: %w", err)
	}
	if err := sqlsafe.Validate(schema); err != nil {
		return "", fmt.Errorf("invalid current_schema %q: %w", schema, err)
	}
	return schema, nil
}

func resolveTableRef(ctx context.Context, db dbQuerier, rawTable, defaultSchema string) (schema, table, safeQualified string, err error) {
	s, t, err := policy.SplitTableName(rawTable)
	if err != nil {
		return "", "", "", err
	}
	if s == "" {
		if defaultSchema != "" {
			s = defaultSchema
		} else {
			s, err = currentSchema(ctx, db)
			if err != nil {
				return "", "", "", err
			}
		}
	}
	safeQualified, err = sqlsafe.QuoteQualified(s, t)
	if err != nil {
		return "", "", "", err
	}
	return s, t, safeQualified, nil
}

// discoverDescendants finds all child tables (from entity.Children) and transitive
// ON DELETE CASCADE descendant tables for hold-checking during plan and batch selection.
func discoverDescendants(ctx context.Context, db dbQuerier, defaultSchema string, entity policy.EntityPolicy) ([]descendantPath, error) {
	if entity.Action != policy.ActionDelete {
		return nil, nil
	}

	rootSchema, rootTable, _, err := resolveTableRef(ctx, db, entity.Table, defaultSchema)
	if err != nil {
		return nil, err
	}

	rootOID, exists, err := lookupTableOID(ctx, db, rootSchema, rootTable)
	if err != nil || !exists {
		return nil, err
	}

	type queueItem struct {
		oid    uint32
		schema string
		table  string
		pk     string
		steps  []joinStep
	}

	visited := map[uint32]bool{rootOID: true}
	queue := []queueItem{{
		oid:    rootOID,
		schema: rootSchema,
		table:  rootTable,
		pk:     entity.PrimaryKey,
	}}

	var out []descendantPath

	// Seed explicit entity.Children from the root entity first.
	for _, child := range entity.Children {
		childSchema, childTable, _, err := resolveTableRef(ctx, db, child.Table, defaultSchema)
		if err != nil {
			return nil, err
		}
		childOID, childExists, err := lookupTableOID(ctx, db, childSchema, childTable)
		if err != nil {
			return nil, err
		}
		if !childExists || visited[childOID] {
			continue
		}
		visited[childOID] = true
		childPK, err := lookupSinglePK(ctx, db, childOID)
		if err != nil {
			return nil, err
		}
		steps := []joinStep{{
			ParentCol:   entity.PrimaryKey,
			ChildSchema: childSchema,
			ChildTable:  childTable,
			ChildCol:    child.ForeignKeyColumn,
		}}
		out = append(out, descendantPath{
			Schema: childSchema,
			Table:  childTable,
			PK:     childPK,
			Role:   audit.RoleChild,
			Steps:  steps,
		})
		queue = append(queue, queueItem{
			oid:    childOID,
			schema: childSchema,
			table:  childTable,
			pk:     childPK,
			steps:  steps,
		})
	}

	// Traverse ON DELETE CASCADE inbound FKs from all queued tables.
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		rows, err := db.Query(ctx, `
			SELECT
				c.conrelid,
				ref_ns.nspname,
				ref_tbl.relname,
				COALESCE(array_agg(ref_att.attname::text ORDER BY u.ord), '{}') AS ref_cols,
				COALESCE(array_agg(target_att.attname::text ORDER BY u.ord), '{}') AS target_cols
			FROM pg_constraint c
			JOIN pg_class ref_tbl ON ref_tbl.oid = c.conrelid
			JOIN pg_namespace ref_ns ON ref_ns.oid = ref_tbl.relnamespace
			LEFT JOIN LATERAL unnest(c.conkey, c.confkey) WITH ORDINALITY AS u(conatt, confatt, ord) ON true
			LEFT JOIN pg_attribute ref_att ON ref_att.attrelid = c.conrelid AND ref_att.attnum = u.conatt
			LEFT JOIN pg_attribute target_att ON target_att.attrelid = c.confrelid AND target_att.attnum = u.confatt
			WHERE c.contype = 'f'
			  AND c.confrelid = $1
			  AND c.confdeltype = 'c'
			GROUP BY c.oid, c.conrelid, ref_ns.nspname, ref_tbl.relname
			ORDER BY ref_ns.nspname, ref_tbl.relname, c.oid
		`, curr.oid)
		if err != nil {
			return nil, fmt.Errorf("discover cascade descendants of %s.%s: %w", curr.schema, curr.table, err)
		}

		type cascadeEdge struct {
			oid        uint32
			schema     string
			table      string
			refCols    []string
			targetCols []string
		}
		var edges []cascadeEdge
		for rows.Next() {
			var e cascadeEdge
			if err := rows.Scan(&e.oid, &e.schema, &e.table, &e.refCols, &e.targetCols); err != nil {
				rows.Close()
				return nil, err
			}
			edges = append(edges, e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		for _, e := range edges {
			if visited[e.oid] || len(e.refCols) != 1 || len(e.targetCols) != 1 {
				continue
			}
			visited[e.oid] = true
			childPK, err := lookupSinglePK(ctx, db, e.oid)
			if err != nil {
				return nil, err
			}
			newSteps := make([]joinStep, len(curr.steps), len(curr.steps)+1)
			copy(newSteps, curr.steps)
			newSteps = append(newSteps, joinStep{
				ParentCol:   e.targetCols[0],
				ChildSchema: e.schema,
				ChildTable:  e.table,
				ChildCol:    e.refCols[0],
			})
			out = append(out, descendantPath{
				Schema: e.schema,
				Table:  e.table,
				PK:     childPK,
				Role:   audit.RoleCascade,
				Steps:  newSteps,
			})
			queue = append(queue, queueItem{
				oid:    e.oid,
				schema: e.schema,
				table:  e.table,
				pk:     childPK,
				steps:  newSteps,
			})
		}
	}

	return out, nil
}

func lookupSinglePK(ctx context.Context, db dbQuerier, tableOID uint32) (string, error) {
	rows, err := db.Query(ctx, `
		SELECT a.attname
		FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = $1
		  AND i.indisprimary
		ORDER BY array_position(i.indkey, a.attnum)
	`, tableOID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return "", err
		}
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(cols) != 1 {
		return "", nil
	}
	return cols[0], nil
}

func buildStepJoins(steps []joinStep) (firstTable, firstChildCol, firstParentCol, joins string, err error) {
	if len(steps) == 0 {
		return "", "", "", "", fmt.Errorf("descendant path has no join steps")
	}
	first := steps[0]
	firstTable, err = sqlsafe.QuoteQualified(first.ChildSchema, first.ChildTable)
	if err != nil {
		return "", "", "", "", err
	}
	firstChildCol, err = sqlsafe.Quote(first.ChildCol)
	if err != nil {
		return "", "", "", "", err
	}
	firstParentCol, err = sqlsafe.Quote(first.ParentCol)
	if err != nil {
		return "", "", "", "", err
	}

	var b strings.Builder
	for i := 1; i < len(steps); i++ {
		st := steps[i]
		safeStepTable, err := sqlsafe.QuoteQualified(st.ChildSchema, st.ChildTable)
		if err != nil {
			return "", "", "", "", err
		}
		safeStepChildCol, err := sqlsafe.Quote(st.ChildCol)
		if err != nil {
			return "", "", "", "", err
		}
		safeStepParentCol, err := sqlsafe.Quote(st.ParentCol)
		if err != nil {
			return "", "", "", "", err
		}
		fmt.Fprintf(&b, " JOIN %s d%d ON d%d.%s = d%d.%s",
			safeStepTable, i, i, safeStepChildCol, i-1, safeStepParentCol)
	}
	return firstTable, firstChildCol, firstParentCol, b.String(), nil
}

// countDescendantRows counts rows in a descendant table reachable from the given root IDs.
// Must be called before deleting the parent or intermediate child rows in the batch transaction.
func countDescendantRows(ctx context.Context, db dbQuerier, d descendantPath, typedRootIDs any) (int64, error) {
	firstTable, firstChildCol, _, joins, err := buildStepJoins(d.Steps)
	if err != nil {
		return 0, err
	}
	countSQL := fmt.Sprintf(
		"SELECT COUNT(*) FROM %s d0%s WHERE d0.%s = ANY($1)",
		firstTable, joins, firstChildCol,
	)
	var count int64
	if err := db.QueryRow(ctx, countSQL, typedRootIDs).Scan(&count); err != nil {
		return 0, fmt.Errorf("count descendant %s.%s: %w", d.Schema, d.Table, err)
	}
	return count, nil
}

// buildHoldExistsExpr builds a SQL boolean expression that evaluates to true if the root row
// (referenced by rootAlias) OR any of its child / ON DELETE CASCADE descendant rows has an
// active hold in lethe_holds matching (table_schema, table_name, record_id).
func buildHoldExistsExpr(
	rootAlias, rootSchema, rootTable, rootPK string,
	descendants []descendantPath,
	runStartParam string,
	args *[]any,
) (string, error) {
	addArg := func(v any) string {
		*args = append(*args, v)
		return fmt.Sprintf("$%d", len(*args))
	}

	safeRootPK, err := sqlsafe.Quote(rootPK)
	if err != nil {
		return "", err
	}

	schemaParam := addArg(rootSchema)
	tableParam := addArg(rootTable)
	parts := []string{
		fmt.Sprintf(`EXISTS (
			SELECT 1 FROM lethe_holds h
			WHERE h.table_schema = %s
			  AND h.table_name = %s
			  AND h.record_id = %s.%s::text
			  AND h.released_at IS NULL
			  AND (h.until IS NULL OR h.until > %s)
		)`, schemaParam, tableParam, rootAlias, safeRootPK, runStartParam),
	}

	for _, d := range descendants {
		if len(d.Steps) == 0 || d.PK == "" {
			continue
		}
		safeFirstTable, safeFirstChildCol, safeFirstParentCol, joins, err := buildStepJoins(d.Steps)
		if err != nil {
			return "", err
		}

		lastAlias := fmt.Sprintf("d%d", len(d.Steps)-1)
		safeDescPK, err := sqlsafe.Quote(d.PK)
		if err != nil {
			return "", err
		}
		dSchemaParam := addArg(d.Schema)
		dTableParam := addArg(d.Table)

		expr := fmt.Sprintf(`EXISTS (
			SELECT 1 FROM %s d0%s
			JOIN lethe_holds h ON h.table_schema = %s
			  AND h.table_name = %s
			  AND h.record_id = %s.%s::text
			  AND h.released_at IS NULL
			  AND (h.until IS NULL OR h.until > %s)
			WHERE d0.%s = %s.%s
		)`, safeFirstTable, joins, dSchemaParam, dTableParam, lastAlias, safeDescPK, runStartParam, safeFirstChildCol, rootAlias, safeFirstParentCol)
		parts = append(parts, expr)
	}

	if len(parts) == 1 {
		return parts[0], nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", nil
}

// ensure pool satisfies dbQuerier at compile time.
var _ dbQuerier = (*pgxpool.Pool)(nil)
var _ dbQuerier = (pgx.Tx)(nil)
