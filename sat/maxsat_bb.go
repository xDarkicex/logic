package sat

import (
	"sort"
	"time"

	"github.com/xDarkicex/memory"
)

// SoftClause is a weighted clause whose satisfaction is preferred but optional.
// Violating it costs Weight.
type SoftClause struct {
	Weight float64
	Lits   []Literal
}

// WeightedPartialMaxSAT solves weighted partial MaxSAT by exact branch and
// bound, using the CDCL solver as a from-scratch feasibility oracle at every
// node. All hard clauses must be satisfied; the search minimizes the total
// weight of violated soft clauses. It fits the non-incremental engine (no
// assumptions) and targets small instances (tens of soft clauses).
//
// MaxNodes caps the number of explored B&B nodes; set to 0 for unlimited.
// When the cap is exceeded, Solve returns the best feasible solution found,
// which may not be proven optimal.
//
// After Solve returns, call ResetPool to reclaim the CNFs built during search.
// Not safe for concurrent use.
type WeightedPartialMaxSAT struct {
	hard     [][]Literal
	softs    []SoftClause
	MaxNodes int
}

// bbState carries the mutable branch-and-bound search state.
type bbState struct {
	deadline   time.Time
	best       float64 // lowest dropped weight found; valid when found is true
	found      bool
	bestAssign Assignment
	path       [][]Literal // clauses forced along the current search path
	nodes      int
	maxNodes   int
}

// NewWeightedPartialMaxSAT returns an empty solver.
func NewWeightedPartialMaxSAT() *WeightedPartialMaxSAT {
	return &WeightedPartialMaxSAT{
		hard:  memory.MustPoolSlice[[]Literal](satPool, 0),
		softs: memory.MustPoolSlice[SoftClause](satPool, 0),
	}
}

// AddHardClause adds a clause that every solution must satisfy.
func (m *WeightedPartialMaxSAT) AddHardClause(lits ...Literal) {
	m.hard = append(m.hard, cloneLiterals(lits))
}

// AddHardCNF adds every clause of cnf as a hard clause, e.g. the output of a
// CardinalityEncoder.
func (m *WeightedPartialMaxSAT) AddHardCNF(cnf *CNF) {
	for _, c := range cnf.Clauses {
		m.hard = append(m.hard, cloneLiterals(c.Literals))
	}
}

// AddSoftClause adds a weighted clause; violating it costs weight.
func (m *WeightedPartialMaxSAT) AddSoftClause(weight float64, lits ...Literal) {
	m.softs = append(m.softs, SoftClause{Weight: weight, Lits: cloneLiterals(lits)})
}

// Solve runs branch and bound within the timeout budget and returns the best
// assignment, the total weight of violated soft clauses, and whether any
// feasible solution exists.
func (m *WeightedPartialMaxSAT) Solve(timeout time.Duration) (Assignment, float64, bool) {
	sort.Slice(m.softs, func(i, j int) bool { return m.softs[i].Weight > m.softs[j].Weight })
	st := &bbState{
		deadline: time.Now().Add(timeout),
		path:     memory.MustPoolSlice[[]Literal](satPool, len(m.softs)),
		maxNodes: m.MaxNodes,
	}
	m.branch(st, 0, 0)
	return st.bestAssign, st.best, st.found
}

// branch explores soft clause idx, having already dropped total weight dropped.
func (m *WeightedPartialMaxSAT) branch(st *bbState, idx int, dropped float64) {
	st.nodes++
	if st.maxNodes > 0 && st.nodes > st.maxNodes {
		return
	}
	if st.found && dropped >= st.best {
		return
	}
	if time.Now().After(st.deadline) {
		return
	}
	res := m.solveNode(st.path, st.deadline)
	if res == nil || !res.Satisfiable {
		return
	}
	if idx == len(m.softs) {
		m.recordLeaf(st, dropped, res.Assignment)
		return
	}
	m.branchKeep(st, idx, dropped)
	m.branchDrop(st, idx, dropped)
}

// branchKeep forces soft clause idx to be satisfied (no penalty).
func (m *WeightedPartialMaxSAT) branchKeep(st *bbState, idx int, dropped float64) {
	pre := len(st.path)
	st.path = append(st.path, m.softs[idx].Lits)
	m.branch(st, idx+1, dropped)
	st.path = st.path[:pre]
}

// branchDrop forces soft clause idx to be violated (pays its weight) by adding
// a unit clause for the negation of each of its literals.
func (m *WeightedPartialMaxSAT) branchDrop(st *bbState, idx int, dropped float64) {
	sc := m.softs[idx]
	next := dropped + sc.Weight
	if st.found && next >= st.best {
		return
	}
	pre := len(st.path)
	for _, lit := range sc.Lits {
		st.path = append(st.path, unitClause(lit.Negate()))
	}
	m.branch(st, idx+1, next)
	st.path = st.path[:pre]
}

// recordLeaf updates the incumbent when a complete assignment improves on it.
func (m *WeightedPartialMaxSAT) recordLeaf(st *bbState, dropped float64, a Assignment) {
	if !st.found || dropped < st.best {
		st.best = dropped
		st.found = true
		st.bestAssign = a
	}
}

// solveNode builds hard clauses plus the current path and solves from scratch
// within the remaining time budget. Returns nil when the budget is exhausted.
func (m *WeightedPartialMaxSAT) solveNode(path [][]Literal, deadline time.Time) *SolverResult {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil
	}
	cnf := NewCNF()
	for _, c := range m.hard {
		cnf.AddClause(NewClause(c...))
	}
	for _, c := range path {
		cnf.AddClause(NewClause(c...))
	}
	return NewCDCLSolver().SolveWithTimeout(cnf, remaining)
}

// cloneLiterals copies lits into a pool-backed slice.
func cloneLiterals(lits []Literal) []Literal {
	out := memory.MustPoolSlice[Literal](satPool, len(lits))
	return append(out, lits...)
}

// unitClause returns a pool-backed single-literal clause.
func unitClause(lit Literal) []Literal {
	out := memory.MustPoolSlice[Literal](satPool, 1)
	return append(out, lit)
}
