// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package store_test

import "testing"

// 0067 rebuilds identifiers to widen the kind CHECK. Every row must survive
// with its raw value and provenance, and the table's own constraints with it.
func TestSchema67RebuildsIdentifiersForPMCID(t *testing.T) {
	t.Parallel()
	db := openFixture(t, 66, `
		INSERT INTO work_requests(id, created_at, desired_version) VALUES
		  ('r1','2026-06-01T00:00:00.000000000Z','any'), ('r2','2026-06-01T00:00:00.000000000Z','any');
		INSERT INTO identifiers(work_request_id, kind, value, raw, provenance) VALUES
		  ('r1','doi','10.1000/x','https://doi.org/10.1000/X','submitted'),
		  ('r1','pmid','12','12','adopted');
		INSERT INTO identifiers(work_request_id, kind, value, raw) VALUES ('r2','openalex','W12345','W12345');
	`)
	const all = `SELECT work_request_id, kind, value, raw, provenance FROM identifiers ORDER BY work_request_id, kind`
	assertRows(t, db, all, [][]string{
		{"r1", "doi", "10.1000/x", "https://doi.org/10.1000/X", "submitted"},
		{"r1", "pmid", "12", "12", "adopted"},
		{"r2", "openalex", "W12345", "W12345", "unattested"},
	})
	if _, err := db.DB().Exec(`INSERT INTO identifiers(work_request_id, kind, value, raw, provenance) VALUES ('r2','pmcid','PMC1','PMC1','submitted')`); err != nil {
		t.Fatalf("pmcid row refused: %v", err)
	}
	for name, statement := range map[string]string{
		"unknown kind":       `INSERT INTO identifiers(work_request_id, kind, value, raw) VALUES ('r2','issn','1','1')`,
		"unknown provenance": `INSERT INTO identifiers(work_request_id, kind, value, raw, provenance) VALUES ('r2','isbn','1','1','guess')`,
		"duplicate kind":     `INSERT INTO identifiers(work_request_id, kind, value, raw) VALUES ('r1','doi','10.1000/y','y')`,
		"missing request":    `INSERT INTO identifiers(work_request_id, kind, value, raw) VALUES ('r3','doi','10.1000/y','y')`,
	} {
		if _, err := db.DB().Exec(statement); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	assertRows(t, db, `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'identifiers' AND sql IS NOT NULL`,
		[][]string{{"identifiers_by_value"}})
	if _, err := db.DB().Exec(`DELETE FROM work_requests WHERE id = 'r1'`); err != nil {
		t.Fatal(err)
	}
	assertRows(t, db, `SELECT kind FROM identifiers`, [][]string{{"openalex"}, {"pmcid"}})
}
