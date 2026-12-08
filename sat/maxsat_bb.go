package sat

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/xDarkicex/memory"
)

// SoftClause is a weighted clause whose satisfaction is preferred but optional.
// Violating it costs Weight.
type SoftClause struct {
	Weight float64
	Lits   []Literal
}

// MaxSATSearchStatus classifies the outcome of a WeightedPartialMaxSAT search.
type MaxSATSearchStatus int

const (
	// MaxSATOptimal indicates exhaustive search proved an optimal feasible solution.
	MaxSATOptimal MaxSATSearchStatus = iota
	// MaxSATUnsat indicates exhaustive search proved the hard clauses unsatisfiable.
	MaxSATUnsat
	// MaxSATTimeout indicates the time budget expired before search completion.
	MaxSATTimeout
	// MaxSATNodeLimit indicates MaxNodes was reached before search completion.
	MaxSATNodeLimit
	// MaxSATError indicates an oracle, allocator, or input error halted the search.
	MaxSATError
)

// String returns a human-readable label for s.
func (s MaxSATSearchStatus) String() string {
	switch s {
	case MaxSATOptimal:
		return "optimal"
	case MaxSATUnsat:
		return "unsat"
	case MaxSATTimeout:
		return "timeout"
	case MaxSATNodeLimit:
		return "node_limit"
	case MaxSATError:
		return "error"
	default:
		return "unknown"
	}
}

// MaxSATSearchResult reports the detailed outcome of WeightedPartialMaxSAT.SolveDetailed.
// When Complete is false, Optimal is always false even if an incumbent Assignment
// was found (Found == true).
type MaxSATSearchResult struct {
	Status        MaxSATSearchStatus
	Assignment    Assignment
	DroppedWeight float64
	Found         bool
	Complete      bool
	Optimal       bool
	NodesExplored int
	Error         error
	PeakNodeScope ScopeStats
}

// WeightedPartialMaxSAT solves weighted partial MaxSAT by exact branch and
// bound, using the CDCL solver as a from-scratch feasibility oracle at every
// node. All hard clauses must be satisfied; the search minimizes the total
// weight of violated soft clauses.
//
// Hard and soft clauses are owned by an isolated search-lifetime AllocScope
// that roots all variable names in Go heap memory. Each Solve/SolveDetailed
// invocation uses an AllocScope for its search path and a separate node scope
// that is reset after each oracle call.
//
// Independent WeightedPartialMaxSAT instances are safe for concurrent use in
// separate goroutines. A single instance is NOT safe for concurrent use.
// Call Close when finished to deterministically free search-lifetime memory.
type WeightedPartialMaxSAT struct {
	searchScope     *AllocScope
	cleanup         runtime.Cleanup
	closed          bool
	hard            [][]Literal
	declaredVars    []string
	softs           []SoftClause
	MaxNodes        int
	NodeScopeConfig ScopeConfig
	lastResult      *MaxSATSearchResult
}

// bbState carries the mutable branch-and-bound search state for one SolveDetailed call.
type bbState struct {
	deadline    time.Time
	hasDeadline bool
	softs       []SoftClause
	negUnits    [][][]Literal
	path        [][]Literal
	nodeScope   *AllocScope
	dropped     big.Float
	best        big.Float
	found       bool
	bestAssign  Assignment
	nodes       int
	maxNodes    int
	aborted     bool
	status      MaxSATSearchStatus
	err         error
	peakStats   ScopeStats
}

// NewWeightedPartialMaxSAT returns an empty solver with its own isolated AllocScope.
func NewWeightedPartialMaxSAT() *WeightedPartialMaxSAT {
	return NewWeightedPartialMaxSATWithConfig(DefaultScopeConfig())
}

// NewWeightedPartialMaxSATWithConfig returns an empty solver whose search-lifetime
// and default node-lifetime scopes use cfg.
func NewWeightedPartialMaxSATWithConfig(cfg ScopeConfig) *WeightedPartialMaxSAT {
	scope := NewAllocScope(cfg)
	m := &WeightedPartialMaxSAT{
		searchScope:     scope,
		NodeScopeConfig: cfg,
	}
	m.cleanup = runtime.AddCleanup(m, cleanupAllocScope, scope)
	return m
}

// Close releases all search-lifetime off-heap memory owned by m.
// Safe to call multiple times.
func (m *WeightedPartialMaxSAT) Close() error {
	if m == nil || m.closed {
		return nil
	}
	m.closed = true
	m.cleanup.Stop()
	m.hard = nil
	m.declaredVars = nil
	m.softs = nil
	if m.searchScope == nil {
		return nil
	}
	return m.searchScope.Close()
}

// SearchScopeStats returns telemetry for the solver's search-lifetime AllocScope.
func (m *WeightedPartialMaxSAT) SearchScopeStats() ScopeStats {
	defer runtime.KeepAlive(m)
	if m == nil || m.searchScope == nil {
		return ScopeStats{}
	}
	return m.searchScope.Stats()
}

// LastResult returns the result of the most recent Solve or SolveDetailed call.
func (m *WeightedPartialMaxSAT) LastResult() *MaxSATSearchResult {
	if m == nil {
		return nil
	}
	return m.lastResult
}

// AddHardClause adds a clause that every solution must satisfy.
func (m *WeightedPartialMaxSAT) AddHardClause(lits ...Literal) {
	defer runtime.KeepAlive(m)
	if err := m.addHardClauseErr(lits); err != nil {
		panic(fmt.Errorf("failed to add hard clause: %w", err))
	}
}

func (m *WeightedPartialMaxSAT) addHardClauseErr(lits []Literal) error {
	if m.closed {
		return memory.ErrPoolFreed
	}
	cloned, err := m.searchScope.cloneLiterals(lits)
	if err != nil {
		return err
	}
	m.hard, err = appendScoped(m.searchScope.scratch, m.hard, cloned)
	return err
}

// AddHardCNF adds every clause of cnf as a hard clause, e.g. the output of a
// CardinalityEncoder.
func (m *WeightedPartialMaxSAT) AddHardCNF(cnf *CNF) {
	defer runtime.KeepAlive(m)
	defer runtime.KeepAlive(cnf)
	if cnf == nil {
		return
	}
	if m.closed {
		panic(memory.ErrPoolFreed)
	}
	for _, variable := range cnf.Variables {
		name := m.searchScope.RootString(variable)
		m.declaredVars = mustAppendScoped(m.searchScope.scratch, m.declaredVars, name)
	}
	for _, c := range cnf.Clauses {
		if c != nil && !c.Deleted {
			m.AddHardClause(c.Literals...)
		}
	}
}

// AddSoftClause adds a weighted clause; violating it costs weight.
func (m *WeightedPartialMaxSAT) AddSoftClause(weight float64, lits ...Literal) {
	defer runtime.KeepAlive(m)
	if err := m.addSoftClauseErr(weight, lits); err != nil {
		panic(fmt.Errorf("failed to add soft clause: %w", err))
	}
}

func (m *WeightedPartialMaxSAT) addSoftClauseErr(weight float64, lits []Literal) error {
	if m.closed {
		return memory.ErrPoolFreed
	}
	cloned, err := m.searchScope.prepareClauseLiterals(lits)
	if err != nil {
		return err
	}
	sc := SoftClause{Weight: weight, Lits: cloned}
	m.softs, err = appendScoped(m.searchScope.scratch, m.softs, sc)
	return err
}

// Solve runs branch and bound within the timeout budget and returns the best
// assignment, the total weight of violated soft clauses, and whether any
// feasible solution exists. Call SolveDetailed or LastResult to inspect whether
// optimality or infeasibility was proven vs halted by timeout, MaxNodes, or error.
func (m *WeightedPartialMaxSAT) Solve(timeout time.Duration) (Assignment, float64, bool) {
	res := m.SolveDetailed(timeout)
	return res.Assignment, res.DroppedWeight, res.Found
}

// SolveDetailed runs branch and bound within timeout and returns a complete
// status breakdown distinguishing proven optimality, proven UNSAT, timeout,
// node-limit exhaustion, and oracle/allocator errors.
func (m *WeightedPartialMaxSAT) SolveDetailed(timeout time.Duration) *MaxSATSearchResult {
	defer runtime.KeepAlive(m)
	deadline := time.Now().Add(timeout)
	if err := m.validateBeforeSolve(); err != nil {
		res := &MaxSATSearchResult{Status: MaxSATError, Error: err}
		m.lastResult = res
		return res
	}
	if timeout <= 0 {
		res := &MaxSATSearchResult{
			Status: MaxSATTimeout,
			Error:  wrapSATError(ErrTimeout, "WeightedPartialMaxSAT.SolveDetailed", "timeout budget exhausted"),
		}
		m.lastResult = res
		return res
	}
	res := m.runBranchAndBound(deadline)
	m.lastResult = res
	return res
}

// Finite float64 values are multiples of 2^-1074 and have no bit above
// 2^1023. Allow another 64 bits for the maximum number of terms in a slice.
const maxSATWeightPrecision = 2162

func (m *WeightedPartialMaxSAT) validateBeforeSolve() error {
	if m.closed || m.searchScope == nil {
		return memory.ErrPoolFreed
	}
	var total, term big.Float
	total.SetPrec(maxSATWeightPrecision)
	for _, sc := range m.softs {
		if sc.Weight < 0 || math.IsNaN(sc.Weight) || math.IsInf(sc.Weight, 0) {
			return fmt.Errorf("invalid soft clause weight %v: must be finite and non-negative", sc.Weight)
		}
		if !isTautological(sc.Lits) {
			total.Add(&total, term.SetFloat64(sc.Weight))
		}
	}
	if rounded, _ := total.Float64(); math.IsInf(rounded, 0) {
		return fmt.Errorf("total soft clause weight overflows float64")
	}
	return nil
}

func (m *WeightedPartialMaxSAT) runBranchAndBound(deadline time.Time) *MaxSATSearchResult {
	solveScope := NewAllocScope(DefaultScopeConfig())
	defer func() { _ = solveScope.Close() }()

	nodeScope := NewAllocScope(m.NodeScopeConfig)
	defer func() { _ = nodeScope.Close() }()

	st, err := m.initBBState(solveScope, nodeScope, deadline)
	if err != nil {
		return &MaxSATSearchResult{Status: MaxSATError, Error: err}
	}

	m.branch(st, 0)
	if st.found {
		m.completeAssignment(st.bestAssign)
	}
	st.capturePeak()
	return st.buildResult()
}

func (m *WeightedPartialMaxSAT) initBBState(solveScope, nodeScope *AllocScope, deadline time.Time) (*bbState, error) {
	sortedSofts, err := copyAndSortSofts(solveScope, m.softs)
	if err != nil {
		return nil, err
	}
	negUnits, totalDropUnits, err := precomputeNegatedUnits(solveScope, sortedSofts)
	if err != nil {
		return nil, err
	}
	path, err := allocSlice[[]Literal](solveScope.scratch, len(sortedSofts)+totalDropUnits)
	if err != nil {
		return nil, err
	}
	st := &bbState{
		deadline:    deadline,
		hasDeadline: true,
		softs:       sortedSofts,
		negUnits:    negUnits,
		path:        path,
		nodeScope:   nodeScope,
		maxNodes:    m.MaxNodes,
	}
	st.dropped.SetPrec(maxSATWeightPrecision)
	st.best.SetPrec(maxSATWeightPrecision)
	return st, nil
}

func copyAndSortSofts(scope *AllocScope, src []SoftClause) ([]SoftClause, error) {
	if len(src) == 0 {
		return nil, nil
	}
	out, err := allocSlice[SoftClause](scope.scratch, len(src))
	if err != nil {
		return nil, err
	}
	for _, sc := range src {
		if sc.Weight > 0 && !isTautological(sc.Lits) {
			out = append(out, sc)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Weight > out[j].Weight })
	return out, nil
}

func precomputeNegatedUnits(scope *AllocScope, softs []SoftClause) ([][][]Literal, int, error) {
	if len(softs) == 0 {
		return nil, 0, nil
	}
	all, err := allocSliceLen[[][]Literal](scope.scratch, len(softs))
	if err != nil {
		return nil, 0, err
	}
	total := 0
	for i, sc := range softs {
		units, err := allocSliceLen[[]Literal](scope.scratch, len(sc.Lits))
		if err != nil {
			return nil, 0, err
		}
		for j, lit := range sc.Lits {
			unit, err := allocSlice[Literal](scope.literals, 1)
			if err != nil {
				return nil, 0, err
			}
			units[j] = append(unit, lit.Negate())
			total++
		}
		all[i] = units
	}
	return all, total, nil
}

func (st *bbState) abort(status MaxSATSearchStatus, err error) {
	if !st.aborted {
		st.aborted = true
		st.status = status
		st.err = err
	}
}

func (st *bbState) capturePeak() {
	if st.nodeScope != nil {
		st.peakStats = st.nodeScope.Stats()
	}
}

func (st *bbState) buildResult() *MaxSATSearchResult {
	weight, _ := st.best.Float64()
	res := &MaxSATSearchResult{
		Assignment:    st.bestAssign,
		DroppedWeight: weight,
		Found:         st.found,
		NodesExplored: st.nodes,
		PeakNodeScope: st.peakStats,
	}
	if st.aborted {
		res.Status = st.status
		res.Error = st.err
		res.Complete = false
		res.Optimal = false
		return res
	}
	res.Complete = true
	if st.found {
		res.Status = MaxSATOptimal
		res.Optimal = true
		return res
	}
	res.Status = MaxSATUnsat
	return res
}

// branch explores soft clause idx, having already dropped total weight dropped.
func (m *WeightedPartialMaxSAT) branch(st *bbState, idx int) {
	if st.aborted {
		return
	}
	if st.found && st.dropped.Cmp(&st.best) >= 0 {
		return
	}
	if !st.checkBudgets() {
		return
	}
	st.nodes++
	res := m.solveNode(st)
	if !m.handleNodeResult(st, res) {
		return
	}
	if idx == len(st.softs) {
		m.recordLeaf(st, res.Assignment)
		return
	}
	m.branchKeep(st, idx)
	if !st.aborted {
		m.branchDrop(st, idx)
	}
}

func (st *bbState) checkBudgets() bool {
	if st.maxNodes > 0 && st.nodes >= st.maxNodes {
		st.abort(MaxSATNodeLimit, wrapSATError(ErrMaxNodes, "WeightedPartialMaxSAT.branch", "max nodes limit exceeded"))
		return false
	}
	if st.hasDeadline && time.Now().After(st.deadline) {
		st.abort(MaxSATTimeout, wrapSATError(ErrTimeout, "WeightedPartialMaxSAT.branch", "timeout exceeded"))
		return false
	}
	return true
}

func (m *WeightedPartialMaxSAT) handleNodeResult(st *bbState, res *SolverResult) bool {
	if res == nil {
		st.abort(MaxSATTimeout, wrapSATError(ErrTimeout, "WeightedPartialMaxSAT.solveNode", "timeout exceeded"))
		return false
	}
	if res.Error != nil {
		if errors.Is(res.Error, ErrTimeout) {
			st.abort(MaxSATTimeout, res.Error)
		} else {
			st.abort(MaxSATError, res.Error)
		}
		return false
	}
	return res.Satisfiable
}

// branchKeep forces soft clause idx to be satisfied (no penalty).
func (m *WeightedPartialMaxSAT) branchKeep(st *bbState, idx int) {
	pre := len(st.path)
	st.path = append(st.path, st.softs[idx].Lits)
	m.branch(st, idx+1)
	st.path = st.path[:pre]
}

// branchDrop forces soft clause idx to be violated (pays its weight) by adding
// a unit clause for the negation of each of its literals.
func (m *WeightedPartialMaxSAT) branchDrop(st *bbState, idx int) {
	var weight big.Float
	weight.SetFloat64(st.softs[idx].Weight)
	st.dropped.Add(&st.dropped, &weight)
	pre := len(st.path)
	st.path = append(st.path, st.negUnits[idx]...)
	m.branch(st, idx+1)
	st.path = st.path[:pre]
	st.dropped.Sub(&st.dropped, &weight)
}

// recordLeaf updates the incumbent when a complete assignment improves on it.
func (m *WeightedPartialMaxSAT) recordLeaf(st *bbState, a Assignment) {
	if !st.found || st.dropped.Cmp(&st.best) < 0 {
		st.best.Set(&st.dropped)
		st.found = true
		st.bestAssign = a
	}
}

func (m *WeightedPartialMaxSAT) completeAssignment(a Assignment) {
	for _, variable := range m.declaredVars {
		fillUnassigned(a, variable)
	}
	for _, soft := range m.softs {
		for _, lit := range soft.Lits {
			fillUnassigned(a, lit.Variable)
		}
	}
}

func fillUnassigned(a Assignment, name string) {
	if !a.IsAssigned(name) {
		a[strings.Clone(name)] = false
	}
}

// solveNode builds hard clauses plus the current path in the node-lifetime scope,
// solves from scratch within the remaining time budget, clones any surviving
// assignment to Go-heap memory, and resets the node scope before returning.
func (m *WeightedPartialMaxSAT) solveNode(st *bbState) *SolverResult {
	remaining := time.Until(st.deadline)
	if remaining <= 0 {
		return &SolverResult{
			Error: wrapSATError(ErrTimeout, "WeightedPartialMaxSAT.solveNode", "timeout exceeded"),
		}
	}
	defer func() {
		if resetErr := st.nodeScope.Reset(); resetErr != nil {
			st.abort(MaxSATError, resetErr)
		}
	}()

	cnf, err := m.buildNodeCNF(st.nodeScope, st.path)
	if err != nil {
		return &SolverResult{Error: err}
	}
	solver, err := NewCDCLSolverWithScope(st.nodeScope)
	if err != nil {
		return &SolverResult{Error: err}
	}
	// Infeasible nodes are common. CDCL can prove those directly.
	solver.walkSolver = nil
	defer func() { _ = solver.Close() }()
	remaining = time.Until(st.deadline)
	if remaining <= 0 {
		return &SolverResult{Error: ErrTimeout}
	}
	res := solver.solveWithTimeout(cnf, remaining, true)
	if res != nil && res.Satisfiable && res.Error == nil {
		res.Assignment = cloneDetachedAssignment(res.Assignment)
	}
	return res
}

func (m *WeightedPartialMaxSAT) buildNodeCNF(scope *AllocScope, path [][]Literal) (*CNF, error) {
	cnf, err := scope.NewCNFWithCapacity(len(m.hard)+len(path), len(m.hard)+len(path))
	if err != nil {
		return nil, err
	}
	if err := appendLiteralClauses(scope, cnf, m.hard); err != nil {
		return nil, err
	}
	if err := appendLiteralClauses(scope, cnf, path); err != nil {
		return nil, err
	}
	return cnf, nil
}

func appendLiteralClauses(scope *AllocScope, cnf *CNF, clauses [][]Literal) error {
	for _, lits := range clauses {
		c, err := scope.NewClause(lits...)
		if err != nil {
			return err
		}
		if err := cnf.addClauseErr(c); err != nil {
			return err
		}
	}
	return nil
}

func cloneDetachedAssignment(src Assignment) Assignment {
	out := make(Assignment, len(src))
	for k, v := range src {
		out[strings.Clone(k)] = v
	}
	return out
}
