package database

import (
	"testing"
)

func TestClassifySelect(t *testing.T) {
	p, err := Classify("SELECT * FROM foo")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if p.IsWrite {
		t.Fatal("SELECT should not be a write")
	}
	if !p.ReturnsRows {
		t.Fatal("SELECT should return rows")
	}
	if !p.Cacheable {
		t.Fatal("SELECT should be cacheable")
	}
}

func TestClassifyInsert(t *testing.T) {
	p, err := Classify("INSERT INTO foo (a) VALUES (1)")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.IsWrite {
		t.Fatal("INSERT should be a write")
	}
	if p.ReturnsRows {
		t.Fatal("INSERT without RETURNING should not return rows")
	}
}

func TestClassifyInsertReturning(t *testing.T) {
	p, err := Classify("INSERT INTO foo (a) VALUES (1) RETURNING id")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.IsWrite {
		t.Fatal("INSERT RETURNING should be a write")
	}
	if !p.ReturnsRows {
		t.Fatal("INSERT RETURNING should return rows")
	}
}

func TestClassifyUpdate(t *testing.T) {
	p, err := Classify("UPDATE foo SET a = 1 WHERE id = 2")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.IsWrite {
		t.Fatal("UPDATE should be a write")
	}
}

func TestClassifyDelete(t *testing.T) {
	p, err := Classify("DELETE FROM foo WHERE id = 2")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.IsWrite {
		t.Fatal("DELETE should be a write")
	}
}

func TestClassifyCreate(t *testing.T) {
	p, err := Classify("CREATE TABLE foo (id INTEGER)")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.IsWrite {
		t.Fatal("CREATE should be a write")
	}
}

func TestClassifyUnknown(t *testing.T) {
	_, err := Classify("FOOBAR 123")
	if err == nil {
		t.Fatal("expected error for unknown statement")
	}
}

func TestClassifyEmpty(t *testing.T) {
	_, err := Classify("")
	if err == nil {
		t.Fatal("expected error for empty statement")
	}
}

func TestClassifyWithCte(t *testing.T) {
	p, err := Classify("WITH cte AS (SELECT 1) SELECT * FROM cte")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if p.IsWrite {
		t.Fatal("WITH SELECT should not be a write")
	}
}

func TestClassifyWithWriteCte(t *testing.T) {
	p, err := Classify("WITH cte AS (INSERT INTO foo VALUES (1) RETURNING id) SELECT * FROM cte")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.IsWrite {
		t.Fatal("WITH INSERT should be a write")
	}
}

func TestClassifyExplain(t *testing.T) {
	p, err := Classify("EXPLAIN SELECT * FROM foo")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.ReturnsRows {
		t.Fatal("EXPLAIN should return rows")
	}
}

func TestClassifyComments(t *testing.T) {
	p, err := Classify("-- comment\nSELECT * FROM foo")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if !p.ReturnsRows {
		t.Fatal("SELECT after comment should return rows")
	}
}
