package sat

import (
	"testing"
	"time"

	"github.com/xDarkicex/memory"
)

// cardLits builds a pool-backed slice of positive literals for the given names.
func cardLits(names ...string) []Literal {
	out := memory.MustPoolSlice[Literal](satPool, len(names))
	for _, n := range names {
		out = append(out, Literal{Variable: n})
	}
	return out
}

// solveCard solves cnf with a short timeout and returns satisfiability.
func solveCard(t *testing.T, cnf *CNF) bool {
	t.Helper()
	res := NewCDCLSolver().SolveWithTimeout(cnf, 3*time.Second)
	if res.Error != nil {
		t.Fatalf("solver error: %v", res.Error)
	}
	return res.Satisfiable
}

// forceTrue appends unit clauses asserting each named variable is true.
func forceTrue(cnf *CNF, names ...string) {
	for _, n := range names {
		cnf.AddClause(NewClause(Literal{Variable: n}))
	}
}

// forceFalse appends unit clauses asserting each named variable is false.
func forceFalse(cnf *CNF, names ...string) {
	for _, n := range names {
		cnf.AddClause(NewClause(Literal{Variable: n, Negated: true}))
	}
}

func TestAtMostOnePairwise(t *testing.T) {
	unsat := NewCNF()
	NewCardinalityEncoder(unsat).AtMostOne(cardLits("a", "b", "c", "d"))
	forceTrue(unsat, "a", "b")
	if solveCard(t, unsat) {
		t.Fatal("expected UNSAT: two literals of an at-most-one set forced true")
	}

	sat := NewCNF()
	NewCardinalityEncoder(sat).AtMostOne(cardLits("a", "b", "c", "d"))
	forceTrue(sat, "b")
	if !solveCard(t, sat) {
		t.Fatal("expected SAT: a single true literal satisfies at-most-one")
	}
}

func TestAtMostOneSequential(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"} // n=8 > pairwise limit
	unsat := NewCNF()
	NewCardinalityEncoder(unsat).AtMostOne(cardLits(names...))
	forceTrue(unsat, "c", "f")
	if solveCard(t, unsat) {
		t.Fatal("expected UNSAT: two of eight in at-most-one set forced true")
	}

	sat := NewCNF()
	NewCardinalityEncoder(sat).AtMostOne(cardLits(names...))
	forceTrue(sat, "g")
	if !solveCard(t, sat) {
		t.Fatal("expected SAT: a single true literal satisfies at-most-one")
	}
}

func TestAtMostK(t *testing.T) {
	over := NewCNF()
	NewCardinalityEncoder(over).AtMostK(cardLits("a", "b", "c", "d", "e"), 2)
	forceTrue(over, "a", "b", "c")
	if solveCard(t, over) {
		t.Fatal("expected UNSAT: 3 true exceeds at-most-2")
	}

	atCap := NewCNF()
	NewCardinalityEncoder(atCap).AtMostK(cardLits("a", "b", "c", "d", "e"), 2)
	forceTrue(atCap, "a", "b")
	if !solveCard(t, atCap) {
		t.Fatal("expected SAT: exactly 2 true satisfies at-most-2")
	}
}

func TestAtMostKTrivialAndZero(t *testing.T) {
	// k >= n: no constraint emitted, all-true is allowed.
	trivial := NewCNF()
	NewCardinalityEncoder(trivial).AtMostK(cardLits("a", "b", "c"), 3)
	forceTrue(trivial, "a", "b", "c")
	if !solveCard(t, trivial) {
		t.Fatal("expected SAT: at-most-k with k>=n is vacuous")
	}

	// k == 0: every literal forced false, so any true literal is UNSAT.
	zero := NewCNF()
	NewCardinalityEncoder(zero).AtMostK(cardLits("a", "b", "c"), 0)
	forceTrue(zero, "a")
	if solveCard(t, zero) {
		t.Fatal("expected UNSAT: at-most-0 forbids every literal")
	}
}

func TestAtLeastK(t *testing.T) {
	unsat := NewCNF()
	NewCardinalityEncoder(unsat).AtLeastK(cardLits("a", "b", "c", "d"), 2)
	forceFalse(unsat, "a", "b", "c") // only d may be true => at most 1
	if solveCard(t, unsat) {
		t.Fatal("expected UNSAT: cannot reach at-least-2 with three forced false")
	}

	sat := NewCNF()
	NewCardinalityEncoder(sat).AtLeastK(cardLits("a", "b", "c", "d"), 2)
	forceTrue(sat, "a", "b")
	if !solveCard(t, sat) {
		t.Fatal("expected SAT: two true satisfies at-least-2")
	}
}

func TestAtLeastKImpossible(t *testing.T) {
	cnf := NewCNF()
	NewCardinalityEncoder(cnf).AtLeastK(cardLits("a", "b"), 3) // k > n
	if solveCard(t, cnf) {
		t.Fatal("expected UNSAT: at-least-3 over 2 literals is impossible")
	}
}

func TestExactlyK(t *testing.T) {
	ok := NewCNF()
	NewCardinalityEncoder(ok).ExactlyK(cardLits("a", "b", "c", "d"), 2)
	forceTrue(ok, "a", "b")
	forceFalse(ok, "c", "d")
	if !solveCard(t, ok) {
		t.Fatal("expected SAT: exactly 2 true")
	}

	tooMany := NewCNF()
	NewCardinalityEncoder(tooMany).ExactlyK(cardLits("a", "b", "c", "d"), 2)
	forceTrue(tooMany, "a", "b", "c")
	if solveCard(t, tooMany) {
		t.Fatal("expected UNSAT: 3 true violates exactly-2 upper bound")
	}

	tooFew := NewCNF()
	NewCardinalityEncoder(tooFew).ExactlyK(cardLits("a", "b", "c", "d"), 2)
	forceTrue(tooFew, "a")
	forceFalse(tooFew, "b", "c", "d")
	if solveCard(t, tooFew) {
		t.Fatal("expected UNSAT: 1 true violates exactly-2 lower bound")
	}
}

func TestConstraintsUseDistinctAuxVars(t *testing.T) {
	// Two independent constraints on disjoint literals must not share auxiliary
	// register variables. A satisfying assignment exists only if their ladders
	// are namespaced by constraint id.
	cnf := NewCNF()
	e := NewCardinalityEncoder(cnf)
	e.AtMostK(cardLits("a", "b", "c"), 1)
	e.AtMostK(cardLits("x", "y", "z"), 2)
	forceTrue(cnf, "a", "x", "y")
	forceFalse(cnf, "b", "c", "z")
	if !solveCard(t, cnf) {
		t.Fatal("expected SAT: disjoint constraints must use distinct aux vars")
	}
}
