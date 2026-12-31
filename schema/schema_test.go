package schema

import (
	"context"
	"testing"

	"github.com/effective-security/xdb"
	"github.com/effective-security/xdb/pkg/flake"
	"github.com/effective-security/xdb/xsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const XDB_SQL_DATASOURCE = "sqlserver://127.0.0.1:11434?user id=sa&password=notUsed123_P"
const XDB_PG_DATASOURCE = "postgres://postgres:postgres@127.0.0.1:15433?sslmode=disable"

func TestModel(t *testing.T) {
	var fk *ForeignKey
	assert.Empty(t, fk.ColumnSchemaName())
	assert.Empty(t, fk.RefColumnSchemaName())

	fk = &ForeignKey{
		Name:      "FK_1",
		Table:     "t1",
		Column:    "c1",
		Schema:    "dbo",
		RefTable:  "t2",
		RefColumn: "c2",
		RefSchema: "smb",
	}
	assert.Equal(t, "dbo.t1.c1", fk.ColumnSchemaName())
	assert.Equal(t, "smb.t2.c2", fk.RefColumnSchemaName())

	idx := &Index{
		Name:        "idx",
		ColumnNames: []string{"id", "name"},
		IsPrimary:   true,
		IsUnique:    true,
	}
	idxs := Indexes{idx}
	assert.Equal(t, []string{"idx"}, idxs.Names())

	c := &Column{
		Name:     "org_id",
		Type:     "bigint",
		UdtType:  "int8",
		Nullable: true,
	}
	assert.False(t, c.IsIndex())
	assert.False(t, c.IsPrimary())
	assert.Equal(t, `db:"org_id,int8,null" json:",omitempty"`, c.Tag())
	assert.Equal(t, `{ Name: "org_id", Position: 0, Type: "bigint", UdtType: "int8", Nullable: true }`, c.StructString())

	c2 := &Column{
		Name:      "id",
		Type:      "bigint",
		UdtType:   "int8",
		Nullable:  false,
		MaxLength: 32,
		Ref:       fk,
		Indexes:   idxs,
	}
	assert.True(t, c2.IsIndex())
	assert.True(t, c2.IsPrimary())
	assert.Equal(t, `db:"id,int8,max:32,index,primary,fk:smb.t2.c2" json:",omitempty"`, c2.Tag())
	assert.Equal(t, `{ Name: "id", Position: 0, Type: "bigint", UdtType: "int8", Nullable: false , MaxLength: 32 }`, c2.StructString())

	cols := Columns{c, c2}
	assert.Equal(t, []string{"org_id", "id"}, cols.Names())
}

func TestListSQLServer(t *testing.T) {
	provider, err := xdb.NewProvider(
		XDB_SQL_DATASOURCE,
		"testdb",
		flake.DefaultIDGenerator,
		&xdb.MigrationConfig{
			Source: "../testdata/sql/sqlserver/migrations",
		},
	)
	require.NoError(t, err)
	assert.NotNil(t, provider)
	defer func() {
		err := provider.Close()
		assert.NoError(t, err)
	}()

	require.Equal(t, "sqlserver", provider.Name())
	p := NewProvider(provider.DB(), provider.Name())

	tt, err := p.ListTables(context.Background(), []string{"dbo"}, []string{"Fake"}, true)
	require.NoError(t, err)
	assert.Empty(t, tt)

	fk, err := p.ListForeignKeys(context.Background(), []string{"dbo"}, []string{"orgmember"})
	require.NoError(t, err)
	assert.Equal(t, 4, len(fk))

	tt, err = p.ListTables(context.Background(), []string{"dbo"}, []string{"org"}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, len(tt))

	tt, err = p.ListTables(context.Background(), []string{"dbo"}, []string{"orgmember"}, true)
	require.NoError(t, err)
	assert.Equal(t, 3, len(tt))

	var tr *Table
	for _, t := range tt {
		if t.Name == "org" {
			tr = t
			break
		}
	}
	require.NotNil(t, tr)
	assert.Equal(t, 15, len(tr.Columns))
	assert.Equal(t, 5, len(tr.Indexes))
	require.NotNil(t, tr.PrimaryKey)
	assert.Equal(t, "id", tr.PrimaryKeyName())
	assert.Equal(t, []string{
		"idx_org_email",
		"idx_org_name",
		"idx_org_phone",
		"idx_org_updated_at",
		"PK_orgs",
	}, tr.Indexes.Names())

	// Index columns must follow the index key order, not table column ordinal
	// (in dbo.org, id is column 1 and name is column 2).
	_, err = provider.ExecContext(context.Background(), `DROP INDEX IF EXISTS idx_org_name_id ON [dbo].[org]`)
	require.NoError(t, err)
	_, err = provider.ExecContext(context.Background(), `CREATE NONCLUSTERED INDEX idx_org_name_id ON [dbo].[org] (name, id)`)
	require.NoError(t, err)
	defer func() {
		_, err := provider.ExecContext(context.Background(), `DROP INDEX IF EXISTS idx_org_name_id ON [dbo].[org]`)
		assert.NoError(t, err)
	}()

	tt, err = NewProvider(provider.DB(), provider.Name()).ListTables(context.Background(), []string{"dbo"}, []string{"org"}, false)
	require.NoError(t, err)
	require.Len(t, tt, 1)
	var nameIDIdx *Index
	for _, idx := range tt[0].Indexes {
		if idx.Name == "idx_org_name_id" {
			nameIDIdx = idx
			break
		}
	}
	require.NotNil(t, nameIDIdx)
	assert.Equal(t, []string{"name", "id"}, nameIDIdx.ColumnNames)

	tt, err = p.ListViews(context.Background(), []string{"dbo"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, len(tt))
}

func TestListPostgres(t *testing.T) {
	provider, err := xdb.NewProvider(
		XDB_PG_DATASOURCE,
		"testdb",
		flake.DefaultIDGenerator,
		&xdb.MigrationConfig{
			Source: "../testdata/sql/postgres/migrations",
		},
	)
	require.NoError(t, err)
	assert.NotNil(t, provider)
	defer func() {
		err := provider.Close()
		assert.NoError(t, err)
	}()

	require.Equal(t, "postgres", provider.Name())
	p := NewProvider(provider.DB(), provider.Name())

	tt, err := p.ListTables(context.Background(), []string{"public"}, []string{"Fake"}, true)
	require.NoError(t, err)
	assert.Empty(t, tt)

	fk, err := p.ListForeignKeys(context.Background(), []string{"public"}, []string{"orgmember"})
	require.NoError(t, err)
	assert.NotEmpty(t, fk)

	tt, err = p.ListTables(context.Background(), []string{"public"}, []string{"org"}, true)
	require.NoError(t, err)
	require.Equal(t, 1, len(tt))

	tt, err = p.ListTables(context.Background(), []string{"public"}, []string{"orgmember"}, true)
	require.NoError(t, err)
	assert.Equal(t, 3, len(tt))

	var tr *Table
	for _, t := range tt {
		if t.Name == "org" {
			tr = t
			break
		}
	}
	require.NotNil(t, tr)
	assert.Equal(t, 15, len(tr.Columns))
	assert.Equal(t, 5, len(tr.Indexes))
	require.NotNil(t, tr.PrimaryKey)
	assert.Equal(t, "id", tr.PrimaryKeyName())
	assert.Equal(t, []string{
		"idx_org_email",
		"idx_org_phone",
		"idx_org_updated_at",
		"orgs_pkey",
		"unique_orgs_name",
	}, tr.Indexes.Names())

	// Index columns must follow the index key order, not table column ordinal
	// (in public.org, id is column 1 and name is column 2).
	_, err = provider.ExecContext(context.Background(), `CREATE INDEX IF NOT EXISTS idx_org_name_id ON public.org (name, id)`)
	require.NoError(t, err)
	defer func() {
		_, err := provider.ExecContext(context.Background(), `DROP INDEX IF EXISTS public.idx_org_name_id`)
		assert.NoError(t, err)
	}()

	tt, err = NewProvider(provider.DB(), provider.Name()).ListTables(context.Background(), []string{"public"}, []string{"org"}, false)
	require.NoError(t, err)
	require.Len(t, tt, 1)
	var nameIDIdx *Index
	for _, idx := range tt[0].Indexes {
		if idx.Name == "idx_org_name_id" {
			nameIDIdx = idx
			break
		}
	}
	require.NotNil(t, nameIDIdx)
	assert.Equal(t, []string{"name", "id"}, nameIDIdx.ColumnNames)

	tt, err = p.ListViews(context.Background(), []string{"public"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, len(tt))
}

// execAll runs the statements one by one: SQL Server takes CREATE SCHEMA only
// as the single statement of a batch.
func execAll(t *testing.T, db xdb.DB, stmts []string) {
	t.Helper()
	for _, stmt := range stmts {
		_, err := db.ExecContext(context.Background(), stmt)
		require.NoError(t, err, stmt)
	}
}

// fkRefs renders the keys as "name: column -> referenced column", so a test
// compares the pairs and their count, not the order of the rows.
func fkRefs(keys ForeignKeys) []string {
	var list []string
	for _, k := range keys {
		list = append(list, k.Name+": "+k.ColumnSchemaName()+" -> "+k.RefColumnSchemaName())
	}
	return list
}

// columnTags returns the generated struct tag of each column by its FQN.
func columnTags(tables Tables) map[string]string {
	tags := map[string]string{}
	for _, t := range tables {
		for _, c := range t.Columns {
			tags[c.SchemaName] = c.Tag()
		}
	}
	return tags
}

func TestCompositeForeignKeysPostgres(t *testing.T) {
	provider, err := xdb.NewProvider(XDB_PG_DATASOURCE, "testdb", flake.DefaultIDGenerator, nil)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, provider.Close())
	}()

	ctx := context.Background()
	drop := []string{`DROP SCHEMA IF EXISTS fktest CASCADE`}
	execAll(t, provider, drop)
	defer execAll(t, provider, drop)
	execAll(t, provider, []string{
		`CREATE SCHEMA fktest`,
		`CREATE TABLE fktest.org (id bigint PRIMARY KEY)`,
		`CREATE TABLE fktest.project (
			id bigint PRIMARY KEY,
			org_id bigint NOT NULL REFERENCES fktest.org,
			CONSTRAINT unique_project_org UNIQUE (org_id, id)
		)`,
		`CREATE TABLE fktest.apikey (
			id bigint PRIMARY KEY,
			org_id bigint NOT NULL REFERENCES fktest.org,
			project_id bigint,
			CONSTRAINT fk_project FOREIGN KEY (org_id, project_id)
				REFERENCES fktest.project (org_id, id)
		)`,
		// the constraint name of apikey on another table, and the columns in
		// another order than in the table and in the unique constraint
		`CREATE TABLE fktest.invite (
			id bigint PRIMARY KEY,
			owner_id bigint,
			target_id bigint,
			CONSTRAINT fk_project FOREIGN KEY (target_id, owner_id)
				REFERENCES fktest.project (id, org_id)
		)`,
		// a key to a unique index, which is not a constraint
		`CREATE TABLE fktest.region (country text, code text)`,
		`CREATE UNIQUE INDEX idx_region ON fktest.region (country, code)`,
		`CREATE TABLE fktest.site (
			region_code text,
			region_country text,
			CONSTRAINT fk_region FOREIGN KEY (region_country, region_code)
				REFERENCES fktest.region (country, code)
		)`,
	})

	schemas := []string{"fktest"}
	keys, err := NewProvider(provider.DB(), provider.Name()).ListForeignKeys(ctx, schemas, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"project_org_id_fkey: fktest.project.org_id -> fktest.org.id",
		"apikey_org_id_fkey: fktest.apikey.org_id -> fktest.org.id",
		"fk_project: fktest.apikey.org_id -> fktest.project.org_id",
		"fk_project: fktest.apikey.project_id -> fktest.project.id",
		"fk_project: fktest.invite.target_id -> fktest.project.id",
		"fk_project: fktest.invite.owner_id -> fktest.project.org_id",
		"fk_region: fktest.site.region_country -> fktest.region.country",
		"fk_region: fktest.site.region_code -> fktest.region.code",
	}, fkRefs(keys))

	tables, err := NewProvider(provider.DB(), provider.Name()).ListTables(ctx, schemas, []string{"apikey"}, true)
	require.NoError(t, err)
	assert.Len(t, tables, 3)
	tags := columnTags(tables)
	assert.Equal(t, `db:"project_id,int8,null,fk:fktest.project.id" json:",omitempty"`, tags["fktest.apikey.project_id"])
	// org_id is in two keys: the one declared last is the reference
	assert.Equal(t, `db:"org_id,int8,fk:fktest.project.org_id" json:",omitempty"`, tags["fktest.apikey.org_id"])
}

// TestPartitionedForeignKeysPostgres fails when a key refers to a partition of
// the referenced table: PostgreSQL has a constraint for each of them too.
func TestPartitionedForeignKeysPostgres(t *testing.T) {
	provider, err := xdb.NewProvider(XDB_PG_DATASOURCE, "testdb", flake.DefaultIDGenerator, nil)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, provider.Close())
	}()

	ctx := context.Background()
	drop := []string{`DROP SCHEMA IF EXISTS fkpart CASCADE`}
	execAll(t, provider, drop)
	defer execAll(t, provider, drop)
	execAll(t, provider, []string{
		`CREATE SCHEMA fkpart`,
		`CREATE TABLE fkpart.event (id bigint PRIMARY KEY) PARTITION BY RANGE (id)`,
		`CREATE TABLE fkpart.event_1 PARTITION OF fkpart.event FOR VALUES FROM (0) TO (10)`,
		// a partition with partitions
		`CREATE TABLE fkpart.event_2 PARTITION OF fkpart.event FOR VALUES FROM (10) TO (20)
			PARTITION BY RANGE (id)`,
		`CREATE TABLE fkpart.event_2a PARTITION OF fkpart.event_2 FOR VALUES FROM (10) TO (15)`,
		`CREATE TABLE fkpart.note (
			id bigint PRIMARY KEY,
			event_id bigint CONSTRAINT fk_event REFERENCES fkpart.event
		)`,
		// both sides are partitioned: a partition has the key of its table
		`CREATE TABLE fkpart.log (
			event_id bigint CONSTRAINT fk_log REFERENCES fkpart.event
		) PARTITION BY RANGE (event_id)`,
		`CREATE TABLE fkpart.log_1 PARTITION OF fkpart.log FOR VALUES FROM (0) TO (10)`,
		// a key that is declared to a partition
		`CREATE TABLE fkpart.pin (event_id bigint CONSTRAINT fk_pin REFERENCES fkpart.event_1)`,
		// a partition that is added after the keys
		`CREATE TABLE fkpart.event_3 PARTITION OF fkpart.event FOR VALUES FROM (20) TO (30)`,
		// a table with the key before it becomes a partition
		`CREATE TABLE fkpart.log_2 (
			event_id bigint CONSTRAINT fk_log_2 REFERENCES fkpart.event
		)`,
		`ALTER TABLE fkpart.log ATTACH PARTITION fkpart.log_2 FOR VALUES FROM (10) TO (20)`,
		// a key of two columns to its own table
		`CREATE TABLE fkpart.node (
			id bigint,
			org_id bigint,
			up_id bigint,
			PRIMARY KEY (org_id, id),
			CONSTRAINT fk_up FOREIGN KEY (org_id, up_id) REFERENCES fkpart.node (org_id, id)
		) PARTITION BY LIST (org_id)`,
		`CREATE TABLE fkpart.node_1 PARTITION OF fkpart.node FOR VALUES IN (1)`,
	})

	schemas := []string{"fkpart"}
	p := NewProvider(provider.DB(), provider.Name())
	keys, err := p.ListForeignKeys(ctx, schemas, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"fk_event: fkpart.note.event_id -> fkpart.event.id",
		"fk_log: fkpart.log.event_id -> fkpart.event.id",
		"fk_log: fkpart.log_1.event_id -> fkpart.event.id",
		"fk_log_2: fkpart.log_2.event_id -> fkpart.event.id",
		"fk_pin: fkpart.pin.event_id -> fkpart.event_1.id",
		"fk_up: fkpart.node.org_id -> fkpart.node.org_id",
		"fk_up: fkpart.node.up_id -> fkpart.node.id",
		"fk_up: fkpart.node_1.org_id -> fkpart.node.org_id",
		"fk_up: fkpart.node_1.up_id -> fkpart.node.id",
	}, fkRefs(keys))

	tables, err := p.ListTables(ctx, schemas, []string{"note"}, true)
	require.NoError(t, err)
	assert.Len(t, tables, 2)
	assert.Equal(t, `db:"event_id,int8,null,fk:fkpart.event.id" json:",omitempty"`,
		columnTags(tables)["fkpart.note.event_id"])
}

func TestCompositeForeignKeysSQLServer(t *testing.T) {
	provider, err := xdb.NewProvider(XDB_SQL_DATASOURCE, "testdb", flake.DefaultIDGenerator, nil)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, provider.Close())
	}()

	drop := []string{
		`DROP TABLE IF EXISTS fktest.apikey`,
		`DROP TABLE IF EXISTS fktest.project`,
		`DROP SCHEMA IF EXISTS fktest`,
	}
	execAll(t, provider, drop)
	defer execAll(t, provider, drop)
	execAll(t, provider, []string{
		`CREATE SCHEMA fktest`,
		`CREATE TABLE fktest.project (
			id bigint NOT NULL PRIMARY KEY,
			org_id bigint NOT NULL,
			CONSTRAINT unique_project_org UNIQUE (org_id, id)
		)`,
		`CREATE TABLE fktest.apikey (
			id bigint NOT NULL PRIMARY KEY,
			org_id bigint NOT NULL,
			project_id bigint NULL,
			CONSTRAINT fk_project FOREIGN KEY (org_id, project_id)
				REFERENCES fktest.project (org_id, id)
		)`,
	})

	keys, err := NewProvider(provider.DB(), provider.Name()).ListForeignKeys(context.Background(), []string{"fktest"}, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"fk_project: fktest.apikey.org_id -> fktest.project.org_id",
		"fk_project: fktest.apikey.project_id -> fktest.project.id",
	}, fkRefs(keys))
}

func TestTableInfo(t *testing.T) {
	nulls := map[string]bool{
		"meta": true,
	}
	ti := TableInfo{
		Schema:     "public",
		Name:       "org",
		SchemaName: "public.org",
		Columns:    []string{"id", "meta", "name"},
		PrimaryKey: "id",
		Dialect:    xsql.Postgres,
	}
	assert.Equal(t, "id, meta, name", ti.AllColumns())
	assert.Equal(t, "a.id, NULL, a.name", ti.AliasedColumns("a", nulls))
	assert.Equal(t, "id, NULL, name", ti.AliasedColumns("", nulls))

	assert.Equal(t, `FROM public.org`, ti.From().String())
	assert.Equal(t, "SELECT id, meta, name \nFROM public.org", ti.Select().String())
	assert.Equal(t, "SELECT o.id, NULL, o.name \nFROM public.org o", ti.SelectAliased("o", map[string]bool{"meta": true}).String())
	assert.Equal(t, "SELECT id \nFROM public.org", ti.Select("id").String())
	assert.Equal(t, "UPDATE public.org \nSET id=$1 \nWHERE id = $2", ti.Update().Set("id", nil).Where("id = ?", nil).String())
	assert.Equal(t, "DELETE FROM public.org \nWHERE id = $1", ti.DeleteFrom().Where("id = ?", nil).String())
	assert.Equal(t, "INSERT INTO public.org \n( id \n) VALUES ( $1 \n)", ti.InsertInto().Set("id", nil).String())
}
