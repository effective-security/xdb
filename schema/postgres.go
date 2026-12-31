package schema

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/effective-security/xdb"
)

type postgres struct {
	db xdb.DB
}

const postgresTableNamesWithSchema = `
	SELECT
		table_schema,
		table_name,
		table_type
	FROM
		information_schema.tables
	WHERE
		table_type IN ('BASE TABLE', 'FOREIGN') AND
		table_schema NOT IN ('pg_catalog', 'information_schema')
	ORDER BY
		table_schema,
		table_name,
		table_type
`

func (p postgres) QueryTables(ctx context.Context) (*sql.Rows, error) {
	return p.db.QueryContext(ctx, postgresTableNamesWithSchema)
}

func (p postgres) QueryColumns(ctx context.Context, schema, table string) (*sql.Rows, error) {
	qry := fmt.Sprintf(`
	SELECT column_name, data_type, udt_name, is_nullable, character_maximum_length, ordinal_position 
  	FROM information_schema.columns
 	WHERE table_schema = '%s'
   	AND table_name = '%s';
`, schema, table)

	return p.db.QueryContext(ctx, qry)
}

const postgresQueryViews = `
SELECT
	t.table_schema as table_schema,
	t.table_name as table_name,
	c.column_name,
	c.data_type,
	c.udt_name,
	c.is_nullable,
	c.character_maximum_length,
	c.ordinal_position 
FROM information_schema.tables t
LEFT JOIN information_schema.columns c 
	   ON t.table_schema = c.table_schema 
	   AND t.table_name = c.table_name
WHERE table_type = 'VIEW' 
	AND t.table_schema not in ('information_schema', 'pg_catalog')
ORDER BY table_schema, table_name;`

func (p postgres) QueryViews(ctx context.Context) (*sql.Rows, error) {
	return p.db.QueryContext(ctx, postgresQueryViews)
}

const postgresQueryIndexes = `
SELECT
	i.relname as index_name,
	ix.indisprimary as is_pk,
	ix.indisunique as is_unique,
	array_to_string(array_agg(a.attname ORDER BY array_position(ix.indkey, a.attnum)), ',') as column_names
FROM
	pg_class t,
	pg_class i,
	pg_index ix,
	pg_attribute a,
	pg_indexes ixs
WHERE
	t.oid = ix.indrelid
	and i.oid = ix.indexrelid
	and a.attrelid = t.oid
	and a.attnum = ANY(ix.indkey)
	and t.relkind = 'r'
	and ixs.indexname = i.relname
	and ixs.schemaname = $1
	and ixs.tablename = $2
GROUP BY
	i.relname,
	is_pk,
	is_unique
ORDER BY
	i.relname;
`

func (p postgres) QueryIndexes(ctx context.Context, schema, table string) (*sql.Rows, error) {
	return p.db.QueryContext(ctx, postgresQueryIndexes, schema, table)
}

// postgresQueryForeignKeys reads pg_constraint, where the column at each
// position of conkey references the column at the same position of confkey.
// The information_schema views do not fit: constraint_column_usage has no
// position, constraint names are unique per table only, and
// referential_constraints does not name the target of a key that references a
// unique index. The keys are in the order they were created: when a column is
// in several keys, the last one becomes Column.Ref.
//
// For a key to a partitioned table, PostgreSQL adds a constraint of the same
// table to each partition, whose parent is the declared key: they are skipped.
// The key that a partition inherits also has a parent, of another table.
const postgresQueryForeignKeys = `
SELECT
	c.conname AS constraint_name,
	n.nspname AS table_schema,
	t.relname AS table_name,
	a.attname AS column_name,
	fn.nspname AS foreign_table_schema,
	ft.relname AS foreign_table_name,
	fa.attname AS foreign_column_name
FROM pg_catalog.pg_constraint c
JOIN pg_catalog.pg_class t
	ON t.oid = c.conrelid
JOIN pg_catalog.pg_namespace n
	ON n.oid = t.relnamespace
JOIN pg_catalog.pg_class ft
	ON ft.oid = c.confrelid
JOIN pg_catalog.pg_namespace fn
	ON fn.oid = ft.relnamespace
CROSS JOIN LATERAL unnest(c.conkey, c.confkey)
	WITH ORDINALITY AS k(attnum, fattnum, position)
JOIN pg_catalog.pg_attribute a
	ON a.attrelid = c.conrelid
	AND a.attnum = k.attnum
JOIN pg_catalog.pg_attribute fa
	ON fa.attrelid = c.confrelid
	AND fa.attnum = k.fattnum
LEFT JOIN pg_catalog.pg_constraint pc
	ON pc.oid = c.conparentid
WHERE c.contype = 'f'
	AND pc.conrelid IS DISTINCT FROM c.conrelid
ORDER BY c.oid, k.position;
`

func (p postgres) QueryForeignKeys(ctx context.Context) (*sql.Rows, error) {
	return p.db.QueryContext(ctx, postgresQueryForeignKeys)
}
