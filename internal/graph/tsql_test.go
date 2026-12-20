package graph

import (
	"slices"
	"testing"
)

func TestTSQLBatches(t *testing.T) {
	const script = "\ufeffSET ANSI_NULLS ON\r\nGO\r\n" + `CREATE TABLE dbo.[2026Sales] (id int)
go -- next
CREATE OR ALTER VIEW [dbo].[Totals] AS SELECT * FROM dbo.[2026Sales];
GO 2
CREATE PROC dbo.Report AS
BEGIN
 SET NOCOUNT ON;
 SELECT 'x
GO
y' FROM dbo.Totals;
 /* GO */ EXEC dbo.Save;
END;
GO
ALTER PROCEDURE dbo.Save AS SELECT 1; SELECT 2;
GO
CREATE FUNCTION dbo.F() RETURNS INT AS BEGIN
 DECLARE @i int = 1;
 RETURN @i;
END;
GO
CREATE OR ALTER TRIGGER dbo.Track ON dbo.Totals AFTER INSERT AS
BEGIN
 EXECUTE @rc = dbo.Save;
END;`
	for _, file := range []string{"batch.sql", "batch.TSQL"} {
		got, err := extractFile(file, script)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"dbo.2026sales": "L3-L3", "dbo.totals": "L5-L5", "dbo.report": "L7-L14", "dbo.save": "L16-L16", "dbo.f": "L18-L21", "dbo.track": "L23-L26"}
		for _, n := range got.nodes[1:] {
			if n.Span != want[n.Name] {
				t.Errorf("%s span %s, want %s", n.ID, n.Span, want[n.Name])
			}
			delete(want, n.Name)
		}
		if len(want) > 0 {
			t.Errorf("%s missing %v", file, want)
		}
		edges, _, _ := resolveEdges(got.nodes, got.rawEdges, nil)
		for _, edge := range edges {
			if edge.Relation == "calls" && edge.Line != 13 && edge.Line != 25 {
				t.Errorf("unexpected call line: %v", edge)
			}
		}
		for _, pair := range [][3]string{
			{"totals", "2026sales", "references"},
			{"report", "totals", "references"},
			{"report", "save", "calls"},
			{"track", "save", "calls"},
			{"track", "totals", "references"},
		} {
			if !slices.ContainsFunc(edges, func(e EdgeV1) bool {
				return e.Source == file+"#dbo."+pair[0] && e.Target == file+"#dbo."+pair[1] && string(e.Relation) == pair[2]
			}) {
				t.Errorf("missing %v in %v", pair, edges)
			}
		}
	}
}

func TestTSQLDependencies(t *testing.T) {
	edges, _ := resolveFiles(t, map[string]string{
		"schema.sql": "CREATE TABLE dbo.A(id int); CREATE TABLE dbo.B(id int); CREATE TABLE dbo.C(id int); CREATE TABLE dbo.D(id int);",
		"save.tsql":  "CREATE PROC dbo.Save AS SELECT 1",
		"one.sql":    "CREATE PROC one.Other AS SELECT 1",
		"two.sql":    "CREATE PROC two.Other AS SELECT 1",
		"run.sql": `CREATE PROCEDURE dbo.Run AS
 BEGIN
 SET NOCOUNT ON;
 INSERT INTO dbo.A VALUES(1);
 UPDATE dbo.B SET id=2;
 DELETE FROM dbo.C;
 MERGE INTO dbo.D AS target USING dbo.A AS src ON target.id=src.id WHEN MATCHED THEN DELETE;
 EXEC Save;
 EXEC Other;
 EXEC (@cmd);
 EXEC @cmd;
 EXEC('EXEC one.Other');
 END;`,
	}, nil)
	if len(edges) != 5 {
		t.Fatalf("got %v, want four references and one call", edges)
	}
	for _, e := range edges {
		call := e.Relation == "calls" && e.Target == "save.tsql#dbo.save"
		reference := e.Relation == "references" && slices.Contains([]string{"schema.sql#dbo.a", "schema.sql#dbo.b", "schema.sql#dbo.c", "schema.sql#dbo.d"}, e.Target)
		if e.Source != "run.sql#dbo.run" || !call && !reference {
			t.Errorf("unexpected edge %v", e)
		}
	}
}

func TestSQLQuotedRoutineBoundaries(t *testing.T) {
	const script = `CREATE FUNCTION app.f() RETURNS int AS $body$
BEGIN
 EXECUTE query;
 -- GO
 RETURN 1;
END;
$body$ LANGUAGE plpgsql;
CREATE TABLE app.items (tags int[3]);
CREATE VIEW app.v AS SELECT tags[1] FROM app.items;`
	got, err := extractFile("schema.sql", script)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.nodes) != 4 || got.nodes[1].Span != "L1-L7" || len(got.rawEdges) != 1 || got.rawEdges[0].name != "app.items" {
		t.Fatalf("unexpected SQL extraction: %v, %v", got.nodes, got.rawEdges)
	}
}
