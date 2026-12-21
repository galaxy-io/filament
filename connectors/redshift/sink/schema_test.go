package redshift

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament/rowmodel"
)

var (
	createRE  = regexp.MustCompile(`^CREATE TABLE IF NOT EXISTS ("[^"]+"\."[^"]+")`)
	columnRE  = regexp.MustCompile(`\t"([^"]+)" `)
	alterRE   = regexp.MustCompile(`^ALTER TABLE ("[^"]+"\."[^"]+") ADD COLUMN "([^"]+)"`)
	literalRE = regexp.MustCompile(`'([^']*)'`)
)

// fakeRedshift serves the statements EnsureSchema sends. Like Redshift with
// enable_case_sensitive_identifier off, it stores quoted names in lowercase.
func fakeRedshift(t *testing.T) *pgxpool.Pool {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		serveRedshift(pgproto3.NewBackend(conn, conn))
	}()

	cfg, err := pgxpool.ParseConfig("postgres://u:p@" + listener.Addr().String() + "/db?sslmode=disable&pool_max_conns=1")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func serveRedshift(backend *pgproto3.Backend) {
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	tables := make(map[string][]string)
	for {
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if err := backend.Flush(); err != nil {
			return
		}
		message, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := message.(*pgproto3.Query)
		if !ok {
			return
		}
		rows, err := execRedshift(tables, query.String)
		if err != nil {
			backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42701", Message: err.Error()})
			continue
		}
		if strings.HasPrefix(query.String, "SELECT") {
			backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
				{Name: []byte("column_name"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1},
			}})
		}
		for _, row := range rows {
			backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(row)}})
		}
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
	}
}

func execRedshift(tables map[string][]string, query string) ([]string, error) {
	if match := createRE.FindStringSubmatch(query); match != nil {
		table := foldIdent(match[1])
		if _, exists := tables[table]; !exists {
			for _, column := range columnRE.FindAllStringSubmatch(query, -1) {
				tables[table] = append(tables[table], foldIdent(column[1]))
			}
		}
		return nil, nil
	}
	if match := alterRE.FindStringSubmatch(query); match != nil {
		table, added := foldIdent(match[1]), foldIdent(match[2])
		if slices.Contains(tables[table], added) {
			return nil, fmt.Errorf("column %q of relation %s already exists", added, table)
		}
		tables[table] = append(tables[table], added)
		return nil, nil
	}
	// String comparison is case-sensitive, so a name matches as sent unless
	// the query lowers it.
	names := literalRE.FindAllStringSubmatch(query, -1)
	if len(names) != 2 {
		return nil, fmt.Errorf("unexpected statement %s", query)
	}
	schema, table := names[0][1], names[1][1]
	if strings.Contains(query, "LOWER(table_schema)") {
		schema = strings.ToLower(schema)
	}
	if strings.Contains(query, "LOWER(table_name)") {
		table = strings.ToLower(table)
	}
	return tables[qualified(schema, table)], nil
}

func TestEnsureSchemaFoldsIdentifierCase(t *testing.T) {
	for _, tc := range []struct{ name, schema, table, column string }{
		{"lowercase", "public", "orders", "created_at"},
		{"column", "public", "orders", "createdAt"},
		{"table", "public", "Orders", "created_at"},
		{"schema", "Sales", "orders", "created_at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Sink{pool: fakeRedshift(t), schema: tc.schema, tables: make(map[string]tableDefinition)}
			model := rowmodel.Schema{
				Fields: []rowmodel.Field{
					{Name: "id", Logical: rowmodel.LogicalInt64},
					{Name: tc.column, Logical: rowmodel.LogicalTimestamp, Nullable: true},
				},
				PrimaryKey: []string{"id"},
			}
			if err := s.EnsureSchema(t.Context(), tc.table, model); err != nil {
				t.Fatalf("first run: %v", err)
			}
			model.Fields = append(model.Fields, rowmodel.Field{Name: "updatedAt", Logical: rowmodel.LogicalTimestamp, Nullable: true})
			if err := s.EnsureSchema(t.Context(), tc.table, model); err != nil {
				t.Fatalf("run with a new column: %v", err)
			}
			columns, err := s.columnSet(t.Context(), tc.table)
			if err != nil {
				t.Fatal(err)
			}
			if len(columns) != 3 || !columns["updatedat"] {
				t.Fatalf("columns = %v", columns)
			}
		})
	}
}

func TestEnsureSchemaRejectsFieldsThatFoldTogether(t *testing.T) {
	s := &Sink{pool: fakeRedshift(t), schema: "public", tables: make(map[string]tableDefinition)}
	model := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "Id", Logical: rowmodel.LogicalInt64},
	}}
	err := s.EnsureSchema(t.Context(), "orders", model)
	if err == nil || !strings.Contains(err.Error(), `duplicate field "Id"`) {
		t.Fatalf("err = %v, want duplicate field", err)
	}
}

func TestEnsureSchemaKeepsNonASCIICase(t *testing.T) {
	s := &Sink{pool: fakeRedshift(t), schema: "public", tables: make(map[string]tableDefinition)}
	for _, name := range []string{"ä", "Ä"} {
		model := rowmodel.Schema{Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: name, Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		if err := s.EnsureSchema(t.Context(), "orders", model); err != nil {
			t.Fatalf("field %q: %v", name, err)
		}
	}
	columns, err := s.columnSet(t.Context(), "orders")
	if err != nil {
		t.Fatal(err)
	}
	if len(columns) != 3 {
		t.Fatalf("columns = %v, want id, ä and Ä", columns)
	}
}
