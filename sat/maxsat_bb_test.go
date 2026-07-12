package sat

import (
	"testing"
	"time"
)

// plit returns a positive literal.
func plit(name string) Literal { return Literal{Variable: name} }

// nlit returns a negated literal.
func nlit(name string) Literal { return Literal{Variable: name, Negated: true} }

func TestMaxSATAllKeepFeasible(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	m.AddSoftClause(1.0, plit("a"))
	m.AddSoftClause(1.0, plit("b"))
	m.AddSoftClause(1.0, plit("c"))
	assign, dropped, ok := m.Solve(3 * time.Second)
	if !ok {
		t.Fatal("expected a feasible solution")
	}
	if dropped != 0 {
		t.Fatalf("expected 0 dropped weight, got %v", dropped)
	}
	if !assign["a"] || !assign["b"] || !assign["c"] {
		t.Fatalf("expected all soft clauses kept, got %v", assign)
	}
}

func TestMaxSATMutexForcesDrop(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	m.AddHardClause(nlit("a"), nlit("b")) // not both a and b
	m.AddSoftClause(3.0, plit("a"))
	m.AddSoftClause(2.0, plit("b"))
	assign, dropped, ok := m.Solve(3 * time.Second)
	if !ok {
		t.Fatal("expected a feasible solution")
	}
	if dropped != 2.0 {
		t.Fatalf("expected to drop the weight-2 clause, got dropped=%v", dropped)
	}
	if !assign["a"] || assign["b"] {
		t.Fatalf("expected a kept and b dropped, got %v", assign)
	}
}

func TestMaxSATInfeasibleHard(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	m.AddHardClause(plit("a"))
	m.AddHardClause(nlit("a"))
	m.AddSoftClause(1.0, plit("b"))
	_, _, ok := m.Solve(3 * time.Second)
	if ok {
		t.Fatal("expected infeasible: contradictory hard clauses")
	}
}

func TestMaxSATImplicationAndMutex(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	m.AddHardClause(nlit("b"), plit("a")) // b -> a
	m.AddHardClause(nlit("a"), nlit("b")) // not both a and b
	m.AddSoftClause(1.0, plit("a"))
	m.AddSoftClause(10.0, plit("b"))
	// b implies a but a and b are mutually exclusive => b must be false.
	// Keeping a is free, so optimal drops only b.
	assign, dropped, ok := m.Solve(3 * time.Second)
	if !ok {
		t.Fatal("expected a feasible solution")
	}
	if dropped != 10.0 {
		t.Fatalf("expected to drop only b (weight 10), got dropped=%v", dropped)
	}
	if !assign["a"] || assign["b"] {
		t.Fatalf("expected a kept and b dropped, got %v", assign)
	}
}

func TestMaxSATWithCardinalityEncoder(t *testing.T) {
	cnf := NewCNF()
	NewCardinalityEncoder(cnf).AtMostK(cardLits("a", "b", "c"), 1) // keep at most one
	m := NewWeightedPartialMaxSAT()
	m.AddHardCNF(cnf)
	m.AddSoftClause(3.0, plit("a"))
	m.AddSoftClause(2.0, plit("b"))
	m.AddSoftClause(1.0, plit("c"))
	assign, dropped, ok := m.Solve(3 * time.Second)
	if !ok {
		t.Fatal("expected a feasible solution")
	}
	if dropped != 3.0 {
		t.Fatalf("expected to keep a and drop b+c (weight 3), got dropped=%v", dropped)
	}
	if !assign["a"] || assign["b"] || assign["c"] {
		t.Fatalf("expected only a kept, got %v", assign)
	}
}
