package sat

import (
	"fmt"

	"github.com/xDarkicex/memory"
)

// pairwiseAtMostOneLimit is the literal count at or below which AtMostOne uses
// the quadratic pairwise encoding instead of the sequential counter. Below this
// size the pairwise clauses are cheaper than allocating auxiliary variables.
const pairwiseAtMostOneLimit = 5

// CardinalityEncoder appends Boolean cardinality constraints to a CNF using the
// Sinz (2005) sequential-counter encoding. Auxiliary register variables are
// named with a "__card_" prefix and are unique within a single encoder, so use
// one CardinalityEncoder per CNF. It is not safe for concurrent use.
type CardinalityEncoder struct {
	cnf        *CNF
	constraint int
}

// NewCardinalityEncoder returns an encoder that writes constraints into cnf.
func NewCardinalityEncoder(cnf *CNF) *CardinalityEncoder {
	return &CardinalityEncoder{cnf: cnf}
}

// AtMostOne asserts that at most one of lits is true. It uses a pairwise
// encoding for small inputs and the sequential counter for larger ones.
func (e *CardinalityEncoder) AtMostOne(lits []Literal) {
	n := len(lits)
	if n <= 1 {
		return
	}
	if n <= pairwiseAtMostOneLimit {
		e.atMostOnePairwise(lits)
		return
	}
	e.AtMostK(lits, 1)
}

// AtMostK asserts that at most k of lits are true using the Sinz (2005)
// sequential-counter encoding (O(n*k) clauses and auxiliary variables).
func (e *CardinalityEncoder) AtMostK(lits []Literal, k int) {
	n := len(lits)
	if k >= n {
		return
	}
	if k <= 0 {
		e.forbidAll(lits)
		return
	}
	e.sinzSequential(lits, k, e.nextConstraint())
}

// AtLeastK asserts that at least k of lits are true. It is encoded as an
// at-most-(n-k) constraint over the negated literals.
func (e *CardinalityEncoder) AtLeastK(lits []Literal, k int) {
	n := len(lits)
	if k <= 0 {
		return
	}
	if k > n {
		e.addContradiction()
		return
	}
	e.AtMostK(negateLiterals(lits), n-k)
}

// ExactlyK asserts that exactly k of lits are true.
func (e *CardinalityEncoder) ExactlyK(lits []Literal, k int) {
	e.AtMostK(lits, k)
	e.AtLeastK(lits, k)
}

// nextConstraint returns a fresh constraint id used to namespace auxiliary vars.
func (e *CardinalityEncoder) nextConstraint() int {
	c := e.constraint
	e.constraint++
	return c
}

// addContradiction emits two unit clauses on a fresh variable, forcing UNSAT.
func (e *CardinalityEncoder) addContradiction() {
	f := e.sinzVar(e.nextConstraint(), 0, 0)
	e.cnf.AddClause(NewClause(f))
	e.cnf.AddClause(NewClause(f.Negate()))
}

// forbidAll asserts that every literal in lits is false.
func (e *CardinalityEncoder) forbidAll(lits []Literal) {
	for i := range lits {
		e.cnf.AddClause(NewClause(lits[i].Negate()))
	}
}

// atMostOnePairwise forbids every pair of literals from being true together.
func (e *CardinalityEncoder) atMostOnePairwise(lits []Literal) {
	for i := 0; i < len(lits); i++ {
		for j := i + 1; j < len(lits); j++ {
			e.cnf.AddClause(NewClause(lits[i].Negate(), lits[j].Negate()))
		}
	}
}

// sinzVar returns the positive literal for the Sinz register variable s_{i,j}
// (1-indexed) of the constraint identified by cid.
func (e *CardinalityEncoder) sinzVar(cid, i, j int) Literal {
	return Literal{Variable: fmt.Sprintf("__card_%d_%d_%d", cid, i, j)}
}

// sinzSequential emits the Sinz sequential-counter clauses enforcing that at
// most k of lits are true, for 1 <= k < len(lits).
func (e *CardinalityEncoder) sinzSequential(lits []Literal, k, cid int) {
	n := len(lits)
	e.sinzFirst(lits, k, cid)
	for i := 2; i <= n-1; i++ {
		e.sinzMiddle(lits, k, cid, i)
	}
	e.cnf.AddClause(NewClause(lits[n-1].Negate(), e.sinzVar(cid, n-1, k).Negate()))
}

// sinzFirst emits the boundary clauses for the first literal.
func (e *CardinalityEncoder) sinzFirst(lits []Literal, k, cid int) {
	e.cnf.AddClause(NewClause(lits[0].Negate(), e.sinzVar(cid, 1, 1)))
	for j := 2; j <= k; j++ {
		e.cnf.AddClause(NewClause(e.sinzVar(cid, 1, j).Negate()))
	}
}

// sinzMiddle emits the counter-propagation clauses for literal i, where
// 2 <= i <= n-1.
func (e *CardinalityEncoder) sinzMiddle(lits []Literal, k, cid, i int) {
	xi := lits[i-1]
	e.cnf.AddClause(NewClause(xi.Negate(), e.sinzVar(cid, i, 1)))
	e.cnf.AddClause(NewClause(e.sinzVar(cid, i-1, 1).Negate(), e.sinzVar(cid, i, 1)))
	for j := 2; j <= k; j++ {
		e.cnf.AddClause(NewClause(xi.Negate(), e.sinzVar(cid, i-1, j-1).Negate(), e.sinzVar(cid, i, j)))
		e.cnf.AddClause(NewClause(e.sinzVar(cid, i-1, j).Negate(), e.sinzVar(cid, i, j)))
	}
	e.cnf.AddClause(NewClause(xi.Negate(), e.sinzVar(cid, i-1, k).Negate()))
}

// negateLiterals returns a pool-backed slice containing the negation of each
// input literal.
func negateLiterals(lits []Literal) []Literal {
	out := memory.MustPoolSlice[Literal](satPool, len(lits))
	for i := range lits {
		out = append(out, lits[i].Negate())
	}
	return out
}
