package sat

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/xDarkicex/logic/core"
)

// CDCLSolver implements state-of-the-art CDCL with all modern optimizations.
// Independent CDCLSolver instances own isolated AllocScopes and are safe to run
// concurrently in separate goroutines. A single CDCLSolver instance is NOT safe
// for concurrent Solve calls. Call Close when done to immediately release
// off-heap segments (otherwise a Go cleanup releases them on GC).
type CDCLSolver struct {
	isSolving atomic.Bool // atomic guard for concurrent Solve calls
	scope     *AllocScope
	ownsScope bool
	closed    bool
	cleanup   runtime.Cleanup

	// Core solver state
	statistics   SolverStatistics
	assignment   Assignment
	cnf          *CNF
	inputCNF     *CNF
	trail        DecisionTrail
	startTime    time.Time
	rootConflict bool

	// Advanced CDCL components
	heuristic       Heuristic
	restartStrategy RestartStrategy
	deletionPolicy  ClauseDeletionPolicy
	analyzer        ConflictAnalyzer

	// Two-watched literals optimization (variable-keyed watch lists)
	watchLists map[string][]*WatchedClause // Variable -> clauses watching it
	watchPool  *segmentedArenaPool         // Off-heap segmented pool for watch lists

	// Learned clause management (tiered)
	clauseDatabase *ClauseDatabase
	maxLearnedSize int
	clauseActivity map[int]float64
	clauseDecay    float64

	// Decision level management
	decisionLevel int

	// Variable activity (VSIDS with optimizations)
	variableActivity map[string]float64
	varActivityInc   float64
	varActivityDecay float64

	// Restart and deletion counters
	conflicts        int64
	restartThreshold int64

	// Preprocessing and optimization
	preprocessor *SATPreprocessor

	// Performance optimizations
	conflictLimit    int64
	propagationQueue []Literal
	queueHead        int

	// LBD tracking
	lbdSum          int64 // Sum of all LBDs for average tracking
	glueClauseCount int64 // Count of glue clauses (LBD <= 2)

	// Caches for performance
	unassignedCache []string
	cacheValid      bool

	// Additional performance optimizations
	propagationCache map[string]bool // Cache for propagation state

	// Inprocessor
	inprocessor            Inprocessor
	inprocessConfig        InprocessConfig
	lastInprocess          int64
	inprocessGap           int64
	lastInprocessReduction int   // reduction from last inprocessing run (clauses/vars/units)
	lastInprocessCostNs    int64 // cost of last inprocessing run (nanoseconds)

	// Incremental Lazy Backtracking (ILB)
	ilb *IncrementalLazyBacktrack

	// Chronological backtracking tracking
	chronologicalStats *ChronologicalStats

	// XOR constraint support
	extendedCNF        *ExtendedCNF        // Extended CNF with XOR clauses
	gaussianEliminator *GaussianEliminator // Gaussian eliminator
	xorEnabled         bool                // Enable XOR support

	// XOR-specific statistics
	xorPropagations int64
	xorConflicts    int64
	gaussianRuns    int64

	// Mode switching (focused/stable alternation)
	modeSwitcher *ModeSwitcher

	// WalkSAT pre-solver
	walkSolver *WalkSolver
}

// IncrementalLazyBacktrack manages lazy backtracking optimization
type IncrementalLazyBacktrack struct {
	enabled                bool
	reimplicationQueue     []Literal
	lazyBacktrackLevel     int
	chronologicalEnabled   bool
	reimplicationCache     map[string]bool
	levelImplicationCount  map[int]int
	lastReimplicationCost  int64 // nanoseconds
	reimplicationThreshold int64 // cost threshold for using reimplication
}

// ChronologicalStats tracks chronological backtracking effectiveness
type ChronologicalStats struct {
	chronologicalAttempts  int64
	chronologicalSuccesses int64
	recentSuccessRate      float64
	adaptiveThreshold      int    // maximum level difference for chronological
	successWindow          []bool // sliding window of recent successes
	windowIndex            int
}

func NewIncrementalLazyBacktrack() *IncrementalLazyBacktrack {
	ilb, err := newIncrementalLazyBacktrackWithScope(nil)
	if err != nil {
		panic(err)
	}
	return ilb
}

func newIncrementalLazyBacktrackWithScope(scope *AllocScope) (*IncrementalLazyBacktrack, error) {
	q, err := allocSlice[Literal](scopeOrDefault(scope).scratch, 64)
	if err != nil {
		return nil, err
	}
	return &IncrementalLazyBacktrack{
		enabled:                true,
		reimplicationQueue:     q,
		chronologicalEnabled:   true,
		reimplicationCache:     make(map[string]bool),
		levelImplicationCount:  make(map[int]int),
		reimplicationThreshold: 1000000, // 1ms threshold
	}, nil
}

func NewChronologicalStats() *ChronologicalStats {
	cs, err := newChronologicalStatsWithScope(nil)
	if err != nil {
		panic(err)
	}
	return cs
}

func newChronologicalStatsWithScope(scope *AllocScope) (*ChronologicalStats, error) {
	win, err := allocSliceLen[bool](scopeOrDefault(scope).scratch, 20)
	if err != nil {
		return nil, err
	}
	return &ChronologicalStats{
		adaptiveThreshold: 2,
		successWindow:     win, // 20-conflict sliding window
		recentSuccessRate: 0.5, // Start optimistic
	}, nil
}

// NewCDCLSolver creates a new unified CDCL solver with its own isolated AllocScope.
// Call Close when finished to release off-heap memory deterministically.
func NewCDCLSolver() *CDCLSolver {
	scope := NewAllocScope(DefaultScopeConfig())
	solver, err := newCDCLSolverWithScope(scope, true)
	if err != nil {
		_ = scope.Close()
		panic(err)
	}
	return solver
}

// NewCDCLSolverWithScope creates a CDCL solver that performs all internal
// allocations inside the caller-owned scope. Closing the solver does not close
// the caller's scope.
func NewCDCLSolverWithScope(scope *AllocScope) (*CDCLSolver, error) {
	return newCDCLSolverWithScope(scopeOrDefault(scope), false)
}

func newCDCLSolverWithScope(scope *AllocScope, ownsScope bool) (*CDCLSolver, error) {
	trail, err := newDecisionTrailWithScope(scope)
	if err != nil {
		return nil, err
	}
	ilb, err := newIncrementalLazyBacktrackWithScope(scope)
	if err != nil {
		return nil, err
	}
	chrono, err := newChronologicalStatsWithScope(scope)
	if err != nil {
		return nil, err
	}
	solver := &CDCLSolver{
		scope:              scope,
		ownsScope:          ownsScope,
		statistics:         SolverStatistics{LBDDistribution: make(map[int]int64)},
		assignment:         make(Assignment),
		trail:              trail,
		watchLists:         make(map[string][]*WatchedClause),
		watchPool:          scope.watch,
		maxLearnedSize:     2000,
		clauseActivity:     make(map[int]float64),
		clauseDecay:        0.999,
		variableActivity:   make(map[string]float64),
		varActivityInc:     1.0,
		varActivityDecay:   0.95,
		restartThreshold:   100,
		conflictLimit:      10000000,
		propagationCache:   make(map[string]bool),
		inprocessConfig:    DefaultInprocessConfig(),
		inprocessGap:       4000,
		ilb:                ilb,
		chronologicalStats: chrono,
		gaussianEliminator: newGaussianEliminatorWithScope(scope),
		xorEnabled:         true,
	}
	if err := solver.initScopedComponents(scope); err != nil {
		return nil, err
	}
	if ownsScope {
		solver.cleanup = runtime.AddCleanup(solver, cleanupAllocScope, scope)
	}
	return solver, nil
}

func (c *CDCLSolver) initScopedComponents(scope *AllocScope) error {
	var err error
	if c.heuristic, err = newVSIDSHeuristicWithScope(scope, scopedInitVarCap); err != nil {
		return err
	}
	if c.restartStrategy, err = newLubyRestartStrategyWithScope(scope); err != nil {
		return err
	}
	c.deletionPolicy = newActivityBasedDeletionWithScope(scope)
	if c.analyzer, err = newFirstUIPAnalyzerWithScope(scope); err != nil {
		return err
	}
	c.preprocessor = NewSATPreprocessor()
	c.inprocessor = newModernInprocessorWithScope(scope)
	if c.modeSwitcher, err = newModeSwitcherWithScope(scope); err != nil {
		return err
	}
	c.walkSolver = newWalkSolverWithScope(scope)
	if c.clauseDatabase, err = newClauseDatabaseWithScope(c.maxLearnedSize, 1000, scope); err != nil {
		return err
	}
	return nil
}

// Close releases off-heap memory owned by this CDCLSolver. Safe to call multiple times.
func (c *CDCLSolver) Close() error {
	if c == nil || c.closed {
		return nil
	}
	c.closed = true
	c.inputCNF = nil
	if dt, ok := c.trail.(*DecisionTrailImpl); ok {
		dt.Close()
	}
	if c.ownsScope && c.scope != nil {
		c.cleanup.Stop()
		err := c.scope.Close()
		c.scope = nil
		c.watchPool = nil
		c.ownsScope = false
		return err
	}
	return nil
}

func (c *CDCLSolver) activeScope() *AllocScope {
	return scopeOrDefault(c.scope)
}

func recoverScopeAllocError(res **SolverResult, stats *SolverStatistics) {
	r := recover()
	if r == nil {
		return
	}
	ae, ok := r.(scopeAllocError)
	if !ok {
		panic(r)
	}
	*res = &SolverResult{
		Error:      ae.err,
		Statistics: *stats,
	}
}

// NewAdvancedCDCLSolver creates an alias for backward compatibility
// Deprecated: Use NewCDCLSolver instead, which now includes all advanced features by default
func NewAdvancedCDCLSolver() *CDCLSolver {
	return NewCDCLSolver()
}

// Name returns solver name
func (c *CDCLSolver) Name() string {
	return "CDCL"
}

// Solve solves the SAT problem using CDCL
func (c *CDCLSolver) Solve(cnf *CNF) *SolverResult {
	return c.SolveWithTimeout(cnf, 0)
}

// SolveExtended adds XOR-aware solving method
func (c *CDCLSolver) SolveExtended(ecnf *ExtendedCNF) *SolverResult {
	c.extendedCNF = ecnf
	defer func() { c.extendedCNF = nil }()

	// If no XOR clauses, fall back to regular solving
	if !ecnf.HasXORClauses() {
		return c.Solve(ecnf.CNF)
	}

	return c.SolveWithTimeout(ecnf.CNF, 0)
}

// SolveWithTimeout solves with timeout using advanced CDCL algorithm with inprocessing.
// A timeout <= 0 means no timeout when timeout == 0 (matching Solve), and immediate
// timeout error when timeout < 0.
func (c *CDCLSolver) SolveWithTimeout(cnf *CNF, timeout time.Duration) *SolverResult {
	return c.solveWithTimeout(cnf, timeout, false)
}

func (c *CDCLSolver) solveWithTimeout(cnf *CNF, timeout time.Duration, ownCNF bool) (result *SolverResult) {
	if !c.isSolving.CompareAndSwap(false, true) {
		return &SolverResult{
			Error: core.NewLogicError("sat", "CDCLSolver.SolveWithTimeout", "concurrent Solve calls on the same solver instance are not allowed"),
		}
	}
	defer c.isSolving.Store(false)
	defer runtime.KeepAlive(c)
	defer recoverScopeAllocError(&result, &c.statistics)
	if c.closed {
		return &SolverResult{Error: fmt.Errorf("CDCL solver is closed")}
	}
	defer func() { _ = c.watchPool.reset() }()
	c.startTime = time.Now()
	if timeout < 0 {
		return c.timeoutResult()
	}
	if cnf == nil {
		return &SolverResult{Error: fmt.Errorf("nil CNF")}
	}
	c.inputCNF = nil
	if !ownCNF {
		c.inputCNF = cnf
		cnf = c.copyCNF(cnf)
	}
	c.initSolveState(cnf)
	return c.solveInitialized(timeout)
}

func (c *CDCLSolver) copyCNF(src *CNF) *CNF {
	defer runtime.KeepAlive(src)
	scope := c.activeScope()
	cnf, err := scope.NewCNFWithCapacity(len(src.Clauses), len(src.Variables))
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	for _, name := range src.Variables {
		if err := cnf.trackVariable(name); err != nil {
			panic(scopeAllocError{err: err})
		}
	}
	for _, clause := range src.Clauses {
		if clause == nil || clause.Deleted {
			continue
		}
		copyClause := scope.mustClause(clause.Literals...)
		copyClause.Learned = clause.Learned
		cnf.AddClause(copyClause)
	}
	return cnf
}

func (c *CDCLSolver) solveInitialized(timeout time.Duration) *SolverResult {
	c.rootConflict = !c.seedInitialClauses()
	if !c.rootConflict && c.inprocessConfig.EnableInitialInprocess {
		c.performInprocessing()
	}
	if c.timedOut(timeout) {
		return c.timeoutResult()
	}
	if c.rootConflict {
		return c.unsatResult()
	}
	walkRes := c.tryWalkPresolve()
	if c.timedOut(timeout) {
		return c.timeoutResult()
	}
	if walkRes != nil {
		return walkRes
	}
	return c.runCDCLSearch(timeout)
}

func (c *CDCLSolver) timedOut(timeout time.Duration) bool {
	return timeout > 0 && time.Since(c.startTime) >= timeout
}

func (c *CDCLSolver) timeoutResult() *SolverResult {
	c.statistics.TimeElapsed = time.Since(c.startTime).Nanoseconds()
	return &SolverResult{
		Error:      wrapSATError(ErrTimeout, "CDCLSolver.SolveWithTimeout", "timeout exceeded"),
		Statistics: c.statistics,
	}
}

func (c *CDCLSolver) unsatResult() *SolverResult {
	c.statistics.TimeElapsed = time.Since(c.startTime).Nanoseconds()
	return &SolverResult{Statistics: c.statistics}
}

func (c *CDCLSolver) initSolveState(cnf *CNF) {
	c.cnf = cnf
	c.clauseDatabase.Clear()
	c.rootConflict = false
	c.lastInprocess = 0
	c.assignment = make(Assignment)
	c.statistics = SolverStatistics{LBDDistribution: make(map[int]int64)}
	c.decisionLevel = 0
	c.conflicts = 0
	c.lbdSum = 0
	c.glueClauseCount = 0
	c.propagationQueue = c.propagationQueue[:0]
	c.queueHead = 0
	c.unassignedCache = c.unassignedCache[:0]
	c.cacheValid = false
	c.propagationCache = make(map[string]bool)
	sc := c.activeScope()
	for _, v := range cnf.Variables {
		sc.RootString(v)
	}
	c.trail.Clear()
	c.initializeWatchLists()
	c.initializeHeuristics()
}

func (c *CDCLSolver) seedInitialClauses() bool {
	return c.seedUnits(c.cnf.Clauses)
}

func (c *CDCLSolver) seedUnits(clauses []*Clause) bool {
	for _, clause := range clauses {
		if clause == nil || clause.Deleted {
			continue
		}
		switch len(clause.Literals) {
		case 0:
			return false
		case 1:
			if !c.seedUnitClause(clause) {
				return false
			}
		}
	}
	return true
}

func (c *CDCLSolver) seedUnitClause(clause *Clause) bool {
	lit := clause.Literals[0]
	if !c.assignment.IsAssigned(lit.Variable) {
		c.assign(lit.Variable, !lit.Negated, clause)
		return true
	}
	val := c.assignment[lit.Variable]
	return !((val && lit.Negated) || (!val && !lit.Negated))
}

func (c *CDCLSolver) tryWalkPresolve() *SolverResult {
	if c.walkSolver == nil || c.extendedCNF != nil && c.extendedCNF.HasXORClauses() {
		return nil
	}
	if c.walkSolver.Solve(c.filterIrredundant()) {
		assignment := c.assignmentFromWalk()
		if satisfiesActiveClauses(assignment, c.cnf.Clauses) {
			c.statistics.TimeElapsed = time.Since(c.startTime).Nanoseconds()
			return &SolverResult{Satisfiable: true, Assignment: assignment, Statistics: c.statistics}
		}
	}
	if vsids, ok := c.heuristic.(*VSIDSHeuristic); ok {
		c.walkSolver.ExportPhases(vsids)
	}
	return nil
}

func satisfiesActiveClauses(a Assignment, clauses []*Clause) bool {
	for _, clause := range clauses {
		if clause != nil && !clause.Deleted && a.ConflictsWith(clause) {
			return false
		}
	}
	return true
}

func (c *CDCLSolver) runCDCLSearch(timeout time.Duration) *SolverResult {
	for c.conflicts < c.conflictLimit {
		if c.timedOut(timeout) {
			return c.timeoutResult()
		}
		if res, done := c.cdclStep(); done {
			if c.timedOut(timeout) {
				return c.timeoutResult()
			}
			return res
		}
	}
	c.statistics.TimeElapsed = time.Since(c.startTime).Nanoseconds()
	return &SolverResult{
		Error:      wrapSATError(ErrConflictLimit, "CDCLSolver.SolveWithTimeout", "conflict limit exceeded"),
		Statistics: c.statistics,
	}
}

func (c *CDCLSolver) cdclStep() (*SolverResult, bool) {
	if c.shouldRunInprocessing() {
		c.performInprocessing()
	}
	if c.rootConflict {
		return c.unsatResult(), true
	}
	if c.xorEnabled && c.extendedCNF != nil && c.gaussianEliminator.ShouldRunGaussian(c.conflicts, len(c.extendedCNF.XORClauses)) {
		c.performGaussianElimination()
	}
	if conflict := c.propagateWithXOR(); conflict != nil {
		return c.handleSearchConflict(conflict)
	}
	if c.allVariablesAssigned() {
		return c.finishModel(), true
	}
	decisionVar := c.chooseDecisionVariable()
	c.decisionLevel++
	c.statistics.Decisions++
	c.assign(decisionVar, c.choosePolarity(decisionVar), nil)
	return nil, false
}

func (c *CDCLSolver) finishModel() *SolverResult {
	c.statistics.TimeElapsed = time.Since(c.startTime).Nanoseconds()
	if !satisfiesActiveClauses(c.assignment, c.cnf.Clauses) {
		return &SolverResult{Error: fmt.Errorf("CDCL model violates a clause"), Statistics: c.statistics}
	}
	return &SolverResult{Satisfiable: true, Assignment: c.assignment.Clone(), Statistics: c.statistics}
}

func (c *CDCLSolver) propagateWithXOR() *Clause {
	conflictClause := c.propagate()
	if conflictClause == nil && c.xorEnabled && c.extendedCNF != nil {
		if xorConflict := c.propagateXOR(); xorConflict != nil {
			conflictClause = c.convertXORConflictToClause(xorConflict)
		}
	}
	return conflictClause
}

func (c *CDCLSolver) handleSearchConflict(conflict *Clause) (*SolverResult, bool) {
	c.statistics.Conflicts++
	c.conflicts++

	// A conflict discovered during a replay may precede the current decision.
	level := 0
	for _, lit := range conflict.Literals {
		level = max(level, c.trail.GetLevel(lit.Variable))
	}
	if level == 0 {
		return c.unsatResult(), true
	}
	if level < c.decisionLevel {
		c.backtrack(level)
	}
	learned, backtrackLevel := c.analyzer.Analyze(conflict, c.trail)
	if learned == nil {
		return &SolverResult{Error: fmt.Errorf("CDCL conflict analysis did not derive an asserting clause"), Statistics: c.statistics}, true
	}
	c.learnClause(learned)
	c.statistics.LearnedClauses++
	c.backtrack(backtrackLevel)
	asserting := learned.Literals[0]
	c.assign(asserting.Variable, !asserting.Negated, learned)
	c.heuristic.Update(conflict)
	c.postConflictMaintenance()
	return nil, false
}

func (c *CDCLSolver) postConflictMaintenance() {
	if c.decisionLevel == 0 && c.shouldRunInprocessingAfterBacktrack() {
		c.performInprocessing()
		if c.rootConflict {
			return
		}
	}
	if c.clauseDatabase != nil {
		c.clauseDatabase.PromoteFromRecent(c.conflicts)
		if c.clauseDatabase.Size() > c.maxLearnedSize {
			c.deleteClauses()
		}
	}
	if c.restartStrategy.ShouldRestart(c.statistics) {
		c.restart()
		c.statistics.Restarts++
		if c.modeSwitcher.ShouldSwitch(c.conflicts, c.statistics.Decisions) {
			c.modeSwitcher.Switch(c.conflicts, c.statistics.Decisions)
		}
		if c.shouldRunInprocessingAfterRestart() {
			c.performInprocessing()
		}
	}
}

// performGaussianElimination integrates Gaussian elimination
func (c *CDCLSolver) performGaussianElimination() {
	if c.decisionLevel != 0 {
		return // Only run at root level
	}

	result, err := c.gaussianEliminator.PerformGaussianElimination(c.extendedCNF, c.assignment, c.conflicts)
	if err != nil {
		return
	}

	c.gaussianRuns++

	// Handle contradiction
	if result.ConflictFound {
		c.xorConflicts++
		// This will be handled in the main loop
		return
	}

	// Apply unit propagations
	for _, unit := range result.UnitsLearned {
		value := !unit.Negated
		c.assign(unit.Variable, value, nil)
		c.xorPropagations++
	}

	// Add learned XOR clauses
	for _, xorClause := range result.XORClausesLearned {
		c.extendedCNF.AddXORClause(xorClause)
	}
}

// propagateXOR performs XOR constraint propagation
func (c *CDCLSolver) propagateXOR() *XORClause {
	changed := true
	for changed {
		changed = false
		for _, xorClause := range c.extendedCNF.XORClauses {
			satisfied, result := xorClause.IsSatisfied(c.assignment)
			if satisfied && !result {
				// XOR constraint violated
				return xorClause
			}

			// Check for unit XOR propagation
			unassignedVars := mustAllocSlice[string](c.activeScope().scratch, len(xorClause.Variables))
			xorSum := false
			for _, variable := range xorClause.Variables {
				if value, assigned := c.assignment[variable]; assigned {
					if value {
						xorSum = !xorSum
					}
				} else {
					unassignedVars = append(unassignedVars, variable)
				}
			}

			// Unit XOR propagation
			if len(unassignedVars) == 1 {
				variable := unassignedVars[0]
				// The unassigned variable must make xorSum == xorClause.Parity
				requiredValue := xorSum != xorClause.Parity
				c.assign(variable, requiredValue, nil) // XOR reason handling would need extension
				c.xorPropagations++
				changed = true
			}
		}
	}
	return nil
}

// convertXORConflictToClause converts XOR conflict to proper conflict clause for CDCL analysis
func (c *CDCLSolver) convertXORConflictToClause(xorClause *XORClause) *Clause {
	// For a proper XOR conflict conversion, we need to:
	// 1. Identify the exact nature of the XOR violation
	// 2. Create a clause that prevents the current violating assignment
	// 3. Handle both assigned and unassigned variables correctly
	// 4. Ensure compatibility with CDCL conflict analysis

	scratch := c.activeScope().scratch
	assignedVars := mustAllocSlice[string](scratch, len(xorClause.Variables))
	unassignedVars := mustAllocSlice[string](scratch, len(xorClause.Variables))
	currentXorSum := false

	// Analyze current state of XOR variables
	for _, variable := range xorClause.Variables {
		if value, assigned := c.assignment[variable]; assigned {
			assignedVars = append(assignedVars, variable)
			if value {
				currentXorSum = !currentXorSum
			}
		} else {
			unassignedVars = append(unassignedVars, variable)
		}
	}

	// Determine the type of XOR conflict and create appropriate clause
	if len(unassignedVars) == 0 {
		// All variables assigned - direct XOR violation
		return c.createFullXORConflictClause(xorClause, assignedVars, currentXorSum)
	} else if len(unassignedVars) == 1 {
		// Unit XOR conflict - one unassigned variable
		return c.createUnitXORConflictClause(xorClause, assignedVars, unassignedVars[0], currentXorSum)
	} else {
		// Multiple unassigned variables - create implication-based conflict clause
		return c.createPartialXORConflictClause(xorClause, assignedVars, unassignedVars, currentXorSum)
	}
}

// createFullXORConflictClause handles XOR conflicts where all variables are assigned
func (c *CDCLSolver) createFullXORConflictClause(xorClause *XORClause, assignedVars []string, currentXorSum bool) *Clause {
	// When all variables are assigned and XOR is violated, we create a clause
	// that forces at least one variable to flip its current assignment
	sc := c.activeScope()
	literals := mustAllocSlice[Literal](sc.scratch, len(assignedVars))

	// Add negation of each current assignment to force a change
	for _, variable := range assignedVars {
		currentValue := c.assignment[variable]
		// Create literal that conflicts with current assignment
		literals = append(literals, Literal{
			Variable: variable,
			Negated:  currentValue, // If var is true, add ¬var; if var is false, add var
		})
	}

	// Create the conflict clause
	clause := sc.mustClause(literals...)
	clause.Learned = true
	clause.ConflictType = "XOR_FULL"

	// Set LBD based on decision levels of involved variables
	c.setXORClauseLBD(clause)

	return clause
}

// createUnitXORConflictClause handles XOR conflicts with one unassigned variable
func (c *CDCLSolver) createUnitXORConflictClause(xorClause *XORClause, assignedVars []string, unassignedVar string, currentXorSum bool) *Clause {
	// With one unassigned variable, the XOR constraint determines its required value
	// If this leads to a conflict with other constraints, we create a clause that
	// prevents the current assignment pattern of assigned variables
	requiredValue := currentXorSum != xorClause.Parity
	sc := c.activeScope()
	literals := mustAllocSlice[Literal](sc.scratch, len(assignedVars)+1)

	// Add the required assignment for the unassigned variable
	literals = append(literals, Literal{
		Variable: unassignedVar,
		Negated:  !requiredValue, // Negate to create conflict clause
	})

	// Add negations of current assignments that led to this unit implication
	for _, variable := range assignedVars {
		currentValue := c.assignment[variable]
		literals = append(literals, Literal{
			Variable: variable,
			Negated:  currentValue,
		})
	}

	clause := sc.mustClause(literals...)
	clause.Learned = true
	clause.ConflictType = "XOR_UNIT"
	c.setXORClauseLBD(clause)

	return clause
}

// createPartialXORConflictClause handles XOR conflicts with multiple unassigned variables
func (c *CDCLSolver) createPartialXORConflictClause(xorClause *XORClause, assignedVars []string, unassignedVars []string, currentXorSum bool) *Clause {
	// With multiple unassigned variables, we create a clause that captures
	// the constraint violation based on current partial assignment
	sc := c.activeScope()
	literals := mustAllocSlice[Literal](sc.scratch, len(assignedVars)+len(unassignedVars))

	// Strategy: Create a clause that prevents the current partial assignment
	// while allowing flexibility for unassigned variables

	// Add negations of current assignments
	for _, variable := range assignedVars {
		currentValue := c.assignment[variable]
		literals = append(literals, Literal{
			Variable: variable,
			Negated:  currentValue,
		})
	}

	// For unassigned variables, we need to consider which assignments
	// would be compatible with the XOR constraint given current assignments
	remainingParity := currentXorSum != xorClause.Parity

	// If we need an odd number of unassigned vars to be true for satisfaction,
	// and we can't satisfy it, create appropriate constraint
	if len(unassignedVars) > 0 {
		// Add constraints for unassigned variables based on XOR requirements
		// This is a sophisticated approach that considers the parity constraint
		c.addUnassignedXORConstraints(&literals, unassignedVars, remainingParity)
	}

	clause := sc.mustClause(literals...)
	clause.Learned = true
	clause.ConflictType = "XOR_PARTIAL"
	c.setXORClauseLBD(clause)

	return clause
}

// addUnassignedXORConstraints adds appropriate constraints for unassigned variables in XOR conflicts
func (c *CDCLSolver) addUnassignedXORConstraints(literals *[]Literal, unassignedVars []string, remainingParity bool) {
	// This is a sophisticated constraint generation that considers:
	// 1. The required parity for satisfaction
	// 2. The current decision levels and heuristics
	// 3. The most effective literals for conflict learning

	// Sort unassigned variables by decision order or activity for better conflict clauses
	c.sortVariablesByActivity(unassignedVars)

	// Strategy: Add constraints that capture the XOR violation effectively
	// For XOR constraints, we typically want to avoid certain combinations
	if remainingParity {
		// Need odd number of unassigned vars to be true
		// Add constraints that prevent all false or all true (depending on count)
		if len(unassignedVars)%2 == 0 {
			// Even number of vars, need odd number true - prevent all false
			for _, variable := range unassignedVars {
				*literals = append(*literals, Literal{Variable: variable, Negated: false})
			}
		} else {
			// Odd number of vars, already satisfiable - add most restrictive constraint
			// Choose highest activity variable to force true
			if len(unassignedVars) > 0 {
				*literals = append(*literals, Literal{Variable: unassignedVars[0], Negated: false})
			}
		}
	} else {
		// Need even number of unassigned vars to be true
		if len(unassignedVars)%2 == 1 {
			// Odd number of vars, need even number true - prevent all true
			for _, variable := range unassignedVars {
				*literals = append(*literals, Literal{Variable: variable, Negated: true})
			}
		} else {
			// Even number of vars, already satisfiable - add balanced constraint
			if len(unassignedVars) >= 2 {
				// Force at least one to be false and one to be true for better propagation
				*literals = append(*literals, Literal{Variable: unassignedVars[0], Negated: true})
				*literals = append(*literals, Literal{Variable: unassignedVars[1], Negated: false})
			}
		}
	}
}

// sortVariablesByActivity sorts variables by VSIDS activity for better conflict clause generation
func (c *CDCLSolver) sortVariablesByActivity(variables []string) {
	// Sort in descending order of activity
	for i := 0; i < len(variables)-1; i++ {
		for j := i + 1; j < len(variables); j++ {
			if c.variableActivity[variables[i]] < c.variableActivity[variables[j]] {
				variables[i], variables[j] = variables[j], variables[i]
			}
		}
	}
}

// setXORClauseLBD sets appropriate LBD (Literal Block Distance) for XOR-derived clauses
func (c *CDCLSolver) setXORClauseLBD(clause *Clause) {
	// Calculate LBD based on decision levels of literals in the clause
	levelSet := make(map[int]bool)
	for _, literal := range clause.Literals {
		level := c.trail.GetLevel(literal.Variable)
		if level > 0 { // Don't count level 0 (unit facts)
			levelSet[level] = true
		}
	}

	lbd := len(levelSet)
	if lbd == 0 {
		lbd = 1 // At least 1 for unit clauses
	}

	clause.LBD = lbd

	// Mark as glue clause if LBD is small (good for keeping)
	if lbd <= 2 {
		clause.Glue = true
	}

	// Set activity based on current conflict count for clause management
	if c.clauseActivity != nil {
		c.clauseActivity[clause.ID] = float64(c.conflicts) + float64(lbd)
	}
}

// lazyBacktrack implements incremental lazy backtracking
func (c *CDCLSolver) lazyBacktrack(targetLevel int) {
	if !c.ilb.enabled {
		c.backtrack(targetLevel)
		return
	}

	currentLevel := c.decisionLevel

	// Check if chronological backtracking is beneficial
	if c.shouldUseChronologicalBacktrack(currentLevel, targetLevel) {
		c.performChronologicalBacktrack(targetLevel)
		return
	}

	// Try reimplication if the level difference is small
	if c.canReimplyAtLevel(targetLevel) {
		startTime := time.Now()
		success := c.performReimplication(targetLevel)
		c.ilb.lastReimplicationCost = time.Since(startTime).Nanoseconds()

		if success {
			c.decisionLevel = targetLevel
			return
		}
	}

	// Fall back to traditional backtracking
	c.backtrack(targetLevel)
}

// canReimplyAtLevel checks if reimplication is feasible and beneficial
func (c *CDCLSolver) canReimplyAtLevel(targetLevel int) bool {
	currentLevel := c.decisionLevel

	// Only consider reimplication for small level differences
	if currentLevel-targetLevel > 3 {
		return false
	}

	// Check cost threshold from previous attempts
	if c.ilb.lastReimplicationCost > c.ilb.reimplicationThreshold {
		return false
	}

	// Count implications that would need to be restored
	implicationsToRestore := 0
	for level := targetLevel + 1; level <= currentLevel; level++ {
		implicationsToRestore += c.ilb.levelImplicationCount[level]
	}

	// Only use reimplication if restoration cost is reasonable
	return implicationsToRestore < 50
}

// performReimplication restores implications without full backtracking
func (c *CDCLSolver) performReimplication(targetLevel int) bool {
	c.ilb.reimplicationQueue = c.ilb.reimplicationQueue[:0]
	c.ilb.reimplicationCache = make(map[string]bool)

	// Collect literals that need reimplication
	for variable, value := range c.assignment {
		level := c.trail.GetLevel(variable)
		reason := c.trail.GetReason(variable)

		if level > targetLevel && reason != nil {
			// This is an implied literal that needs restoration
			literal := Literal{Variable: variable, Negated: !value}
			c.ilb.reimplicationQueue = append(c.ilb.reimplicationQueue, literal)
		}
	}

	// Perform selective unassignment (only above target level)
	unassignedVars := mustAllocSlice[string](c.activeScope().scratch, len(c.assignment))
	for variable := range c.assignment {
		if c.trail.GetLevel(variable) > targetLevel {
			unassignedVars = append(unassignedVars, variable)
		}
	}

	// Remove assignments above target level
	for _, variable := range unassignedVars {
		delete(c.assignment, variable)
	}

	// Update trail to target level
	c.trail.Backtrack(targetLevel)

	// Attempt to restore implications through propagation
	return c.performRestorativePropagation()
}

// performRestorativePropagation tries to restore implications through BCP
func (c *CDCLSolver) performRestorativePropagation() bool {
	// Use existing propagation but track success
	conflictClause := c.propagate()
	if conflictClause != nil {
		// Reimplication failed - we have a conflict
		return false
	}

	// Check if we successfully restored the desired implications
	restoredCount := 0
	for _, literal := range c.ilb.reimplicationQueue {
		if c.assignment.IsAssigned(literal.Variable) {
			currentValue := c.assignment[literal.Variable]
			expectedValue := !literal.Negated
			if currentValue == expectedValue {
				restoredCount++
			}
		}
	}

	// Success if we restored most implications
	successRate := float64(restoredCount) / float64(len(c.ilb.reimplicationQueue))
	return successRate > 0.8
}

// shouldUseChronologicalBacktrack decides between chronological and non-chronological
func (c *CDCLSolver) shouldUseChronologicalBacktrack(conflictLevel, computedLevel int) bool {
	if !c.ilb.chronologicalEnabled {
		return false
	}

	levelDiff := conflictLevel - computedLevel

	// Use chronological if difference is small and recent success rate is good
	if levelDiff <= c.chronologicalStats.adaptiveThreshold &&
		c.chronologicalStats.recentSuccessRate > 0.3 {
		return true
	}

	return false
}

// performChronologicalBacktrack implements chronological backtracking
func (c *CDCLSolver) performChronologicalBacktrack(targetLevel int) {
	c.chronologicalStats.chronologicalAttempts++

	// Store state for success measurement
	preConflicts := c.conflicts

	// Perform chronological backtracking (level by level)
	currentLevel := c.decisionLevel
	success := true

	for level := currentLevel; level > targetLevel && success; level-- {
		// Try to backtrack just one level
		c.backtrack(level - 1)

		// Test if this intermediate state is productive
		if !c.isChronologicalStateProductive() {
			success = false
		}
	}

	// Update statistics
	if success && c.conflicts-preConflicts < 10 {
		c.updateChronologicalSuccess(true)
	} else {
		c.updateChronologicalSuccess(false)
	}

	// Fall back to direct backtrack if chronological failed
	if c.decisionLevel != targetLevel {
		c.backtrack(targetLevel)
	}
}

// isChronologicalStateProductive checks if current state is likely to be beneficial
func (c *CDCLSolver) isChronologicalStateProductive() bool {
	// Simple heuristic: check if we have reasonable propagation potential
	unassignedCount := 0
	for _, variable := range c.cnf.Variables {
		if !c.assignment.IsAssigned(variable) {
			unassignedCount++
		}
	}

	// State is productive if we haven't eliminated too many options
	return unassignedCount > len(c.cnf.Variables)/4
}

// updateChronologicalSuccess updates the success rate tracking
func (c *CDCLSolver) updateChronologicalSuccess(success bool) {
	stats := c.chronologicalStats

	// Update sliding window
	stats.successWindow[stats.windowIndex] = success
	stats.windowIndex = (stats.windowIndex + 1) % len(stats.successWindow)

	if success {
		stats.chronologicalSuccesses++
	}

	// Recalculate success rate
	successCount := 0
	for _, s := range stats.successWindow {
		if s {
			successCount++
		}
	}

	stats.recentSuccessRate = float64(successCount) / float64(len(stats.successWindow))

	// Adapt threshold based on success rate
	if stats.recentSuccessRate > 0.6 {
		if stats.adaptiveThreshold < 4 {
			stats.adaptiveThreshold++
		}
	} else if stats.recentSuccessRate < 0.2 {
		if stats.adaptiveThreshold > 1 {
			stats.adaptiveThreshold--
		}
	}
}

// shouldRunInprocessing determines if inprocessing should run based on current state
func (c *CDCLSolver) shouldRunInprocessing() bool {
	// Only run at decision level 0 to avoid corrupting the trail
	if c.decisionLevel != 0 {
		return false
	}

	// Use the adaptive gap consistently
	adaptiveGap := c.calculateAdaptiveInprocessGap()
	if c.conflicts < c.lastInprocess+adaptiveGap {
		return false
	}

	// Don't run if we haven't learned enough clauses
	if c.statistics.LearnedClauses < 100 {
		return false
	}

	// Keep the existing learned-clauses shortcut, but base thresholds on the adaptive gap
	return c.conflicts >= c.lastInprocess+adaptiveGap ||
		c.statistics.LearnedClauses >= c.lastInprocess+adaptiveGap/2
}

// shouldRunInprocessingAfterBacktrack checks if inprocessing should run after backtracking to level 0
func (c *CDCLSolver) shouldRunInprocessingAfterBacktrack() bool {
	gap := c.calculateAdaptiveInprocessGap()
	return c.conflicts > c.lastInprocess+gap*2 &&
		c.statistics.LearnedClauses > 500
}

// shouldRunInprocessingAfterRestart checks if inprocessing should run after restart
func (c *CDCLSolver) shouldRunInprocessingAfterRestart() bool {
	gap := c.calculateAdaptiveInprocessGap()
	return c.statistics.Restarts > 0 &&
		c.statistics.Restarts%3 == 0 &&
		c.conflicts > c.lastInprocess+gap/2
}

// calculateAdaptiveInprocessGap computes dynamic inprocessing interval
func (c *CDCLSolver) calculateAdaptiveInprocessGap() int64 {
	gap := c.inprocessGap
	if c.cnf != nil {
		switch count := len(c.cnf.Clauses); {
		case count < 1000:
			gap /= 2
		case count > 10000:
			gap *= 2
		}
	}
	gap = c.adjustInprocessGapForLearning(gap)
	if c.lastInprocessCostNs > 0 {
		efficiency := float64(c.lastInprocessReduction) / (float64(c.lastInprocessCostNs) / 1e6)
		switch {
		case efficiency > 0.8:
			gap /= 2
		case efficiency < 0.2:
			gap *= 2
		}
	}
	return min(20000, max(1000, gap))
}

func (c *CDCLSolver) adjustInprocessGapForLearning(gap int64) int64 {
	if c.statistics.Conflicts > 0 {
		rate := float64(c.statistics.LearnedClauses) / float64(c.statistics.Conflicts)
		switch {
		case rate > 0.5:
			return int64(float64(gap) * 0.8)
		case rate < 0.1:
			return int64(float64(gap) * 1.5)
		}
	}
	return gap
}

// performInprocessing executes inprocessing and handles state updates
func (c *CDCLSolver) performInprocessing() {
	if c.inprocessor == nil || c.decisionLevel != 0 {
		return
	}

	startTime := time.Now()
	originalClauses, originalVars := len(c.cnf.Clauses), len(c.cnf.Variables)
	if modern, ok := c.inprocessor.(*ModernInprocessor); ok {
		config := modern.config
		passConfig := c.inprocessConfig
		// CDCL returns a model of the input. BVE projects out variables
		// and requires model reconstruction, which the solver does not have.
		passConfig.EnableVariableElim = false
		modern.config = passConfig
		defer func() { modern.config = config }()
	}
	result, err := c.inprocessor.Inprocess(c.cnf, c.assignment, 0)
	if err != nil {
		panic(scopeAllocError{err: err})
	}

	duration := time.Since(startTime).Nanoseconds()
	c.lastInprocess = c.conflicts
	c.statistics.InprocessRuns++
	c.lastInprocessReduction = result.ClausesRemoved + result.ClausesStrengthened +
		result.VariablesEliminated + result.UnitsLearned
	c.lastInprocessCostNs = duration

	if result.FormulaReduced {
		c.statistics.ClausesReduced += int64(originalClauses - len(c.cnf.Clauses))
		c.statistics.VariablesEliminated += int64(originalVars - len(c.cnf.Variables))
		c.rebuildWatchLists()
		c.reseedRoot()
	}
	c.updateHeuristicsAfterInprocessing(result)
	c.adaptInprocessingFrequency(result, duration)
}

// rebuildWatchLists reconstructs watch lists after formula modification
func (c *CDCLSolver) rebuildWatchLists() {
	c.initializeWatchLists()
	for _, clause := range c.clauseDatabase.GetAllClauses() {
		c.watchClause(clause)
	}
}

func (c *CDCLSolver) reseedRoot() {
	c.assignment = make(Assignment)
	c.trail.Clear()
	c.decisionLevel = 0
	c.cacheValid = false
	c.clearPropagationState()
	c.rootConflict = !c.seedInitialClauses() || !c.seedUnits(c.clauseDatabase.GetAllClauses())
}

// updateHeuristicsAfterInprocessing updates heuristics based on inprocessing results
func (c *CDCLSolver) updateHeuristicsAfterInprocessing(result *InprocessResult) {
	// Re-initialize variable activities for eliminated/modified variables
	c.initializeHeuristics()

	// Boost activity of variables in strengthened clauses
	if result.ClausesStrengthened > 0 {
		for _, clause := range c.cnf.Clauses {
			if clause.Learned && len(clause.Literals) <= 5 { // Likely strengthened
				for _, lit := range clause.Literals {
					c.bumpVariableActivity(lit.Variable)
				}
			}
		}
	}
}

// adaptInprocessingFrequency adjusts inprocessing parameters based on effectiveness
func (c *CDCLSolver) adaptInprocessingFrequency(result *InprocessResult, duration int64) {
	totalReductions := result.ClausesRemoved + result.ClausesStrengthened + result.VariablesEliminated

	// If inprocessing was very effective, run more frequently
	if totalReductions > 50 {
		c.inprocessGap = int64(float64(c.inprocessGap) * 0.8)
	} else if totalReductions < 5 {
		// If not very effective, run less frequently
		c.inprocessGap = int64(float64(c.inprocessGap) * 1.2)
	}

	// Bounds checking
	if c.inprocessGap < 1000 {
		c.inprocessGap = 1000
	} else if c.inprocessGap > 20000 {
		c.inprocessGap = 20000
	}
}

// propagate implements optimized BCP with two-watched literals
func (c *CDCLSolver) propagate() *Clause {
	defer c.clearPropagationState()
	for c.queueHead < len(c.propagationQueue) {
		falseLit := c.propagationQueue[c.queueHead]
		c.queueHead++
		if conflict := c.propagateWatchedLiteral(falseLit); conflict != nil {
			return conflict
		}
	}
	return nil
}

func (c *CDCLSolver) propagateWatchedLiteral(falseLit Literal) *Clause {
	watched := c.watchLists[falseLit.Variable]
	kept := watched[:0]
	for i, wc := range watched {
		if wc == nil || wc.Clause == nil || wc.Clause.Deleted {
			continue
		}
		conflict, keep := c.processWatchedClause(wc, falseLit)
		if keep {
			kept = append(kept, wc)
		}
		if conflict != nil {
			kept = append(kept, watched[i+1:]...)
			c.watchLists[falseLit.Variable] = kept
			return conflict
		}
	}
	clear(watched[len(kept):])
	c.watchLists[falseLit.Variable] = kept
	return nil
}

// processWatchedClause processes a single watched clause during propagation.
// Returns (conflictClause, keepInCurrentWatchList)
func (c *CDCLSolver) processWatchedClause(wc *WatchedClause, falseLit Literal) (*Clause, bool) {
	watch, other := &wc.Watch1, wc.Watch2
	if !matchesWatch(wc.Clause.Literals, *watch, falseLit) {
		watch, other = &wc.Watch2, wc.Watch1
		if !matchesWatch(wc.Clause.Literals, *watch, falseLit) {
			return nil, true
		}
	}
	if other < 0 {
		return wc.Clause, true
	}
	otherLit := wc.Clause.Literals[other]
	if value, assigned := c.assignment[otherLit.Variable]; assigned && value != otherLit.Negated {
		return nil, true
	}
	if newWatch := c.findNewWatch(wc, *watch); newWatch >= 0 {
		*watch = newWatch
		c.appendWatch(wc.Clause.Literals[newWatch].Variable, wc)
		return nil, false
	}
	if c.assignment.IsAssigned(otherLit.Variable) {
		return wc.Clause, true
	}
	c.assign(otherLit.Variable, !otherLit.Negated, wc.Clause)
	c.statistics.Propagations++
	return nil, true
}

func matchesWatch(lits []Literal, index int, target Literal) bool {
	return index >= 0 && index < len(lits) && lits[index].Equals(target)
}

// clearPropagationState resets the state variables for the next propagation
func (c *CDCLSolver) clearPropagationState() {
	c.propagationQueue = c.propagationQueue[:0]
	c.queueHead = 0
	c.propagationCache = make(map[string]bool)
}

// Helper methods for advanced CDCL
func (c *CDCLSolver) findNewWatch(wc *WatchedClause, excludeIdx int) int {
	for i, lit := range wc.Clause.Literals {
		if i == wc.Watch1 || i == wc.Watch2 || i == excludeIdx {
			continue
		}
		if value, assigned := c.assignment[lit.Variable]; !assigned || value != lit.Negated {
			return i
		}
	}
	return -1
}

func (c *CDCLSolver) allocWatchedClause(clause *Clause, watch1, watch2 int, blocker Literal) *WatchedClause {
	pool := c.watchPool
	if pool == nil {
		pool = c.activeScope().watch
		c.watchPool = pool
	}
	wc := mustAllocOne[WatchedClause](pool)
	wc.Clause = clause
	wc.Watch1 = watch1
	wc.Watch2 = watch2
	if blocker.Variable != "" {
		blocker.Variable = c.activeScope().RootString(blocker.Variable)
	}
	wc.Blocker = blocker
	return wc
}

// appendWatch adds a WatchedClause to a variable's watch list, using the memory pool for backing arrays
func (c *CDCLSolver) appendWatch(variable string, wc *WatchedClause) {
	list := c.watchLists[variable]
	if len(list) == cap(list) {
		newCap := cap(list) * 2
		if newCap == 0 {
			newCap = 8
		}
		// Allocate new backing array off-heap
		newList := mustAllocSlice[*WatchedClause](c.watchPool, newCap)
		list = append(newList, list...)
	}
	list = append(list, wc)
	c.watchLists[variable] = list
}

func (c *CDCLSolver) assign(variable string, value bool, reason *Clause) {
	c.assignment[variable] = value
	c.trail.Assign(variable, value, c.decisionLevel, reason)
	c.cacheValid = false // Invalidate unassigned cache

	// Track implications for ILB
	if reason != nil && c.ilb != nil {
		c.ilb.levelImplicationCount[c.decisionLevel]++
	}

	// Add to propagation queue
	falseLit := Literal{Variable: variable, Negated: value}
	c.propagationQueue = mustAppendScoped(c.activeScope().scratch, c.propagationQueue, falseLit)
}

func (c *CDCLSolver) learnClause(clause *Clause) {
	clause.Learned = true
	clause.ID = c.cnf.nextID
	c.cnf.nextID++
	c.clauseActivity[clause.ID] = 1.0

	// Track LBD statistics
	c.lbdSum += int64(clause.LBD)
	if clause.Glue {
		c.glueClauseCount++
		c.statistics.GlueClauses = c.glueClauseCount
	}

	// Update LBD distribution
	c.statistics.LBDDistribution[clause.LBD]++

	// Update average LBD
	if c.statistics.LearnedClauses > 0 {
		c.statistics.AvgLBD = float64(c.lbdSum) / float64(c.statistics.LearnedClauses)
	}

	// Add to tiered clause database as a recent clause with protection
	if c.clauseDatabase != nil {
		c.clauseDatabase.AddClause(clause, c.conflicts)
	}

	c.watchClause(clause)

	// Update variable activities
	for _, lit := range clause.Literals {
		c.bumpVariableActivity(lit.Variable)
	}
}

// selectBestBlocker selects the best blocking literal based on decision level
func (c *CDCLSolver) selectBestBlocker(clause *Clause) Literal {
	if len(clause.Literals) == 0 {
		return Literal{}
	}

	// Select literal from highest decision level as blocker
	bestLit := clause.Literals[0]
	bestLevel := c.trail.GetLevel(bestLit.Variable)

	for _, lit := range clause.Literals[1:] {
		level := c.trail.GetLevel(lit.Variable)
		if level > bestLevel {
			bestLevel = level
			bestLit = lit
		}
	}

	return bestLit
}

func (c *CDCLSolver) allVariablesAssigned() bool {
	if c.cnf == nil {
		return true
	}

	for _, variable := range c.cnf.Variables {
		if !c.assignment.IsAssigned(variable) {
			return false
		}
	}
	return true
}

func (c *CDCLSolver) chooseDecisionVariable() string {
	if c.cnf == nil {
		return ""
	}
	c.cacheUnassignedVariables()
	if len(c.unassignedCache) == 0 {
		return ""
	}
	if c.modeSwitcher.Mode() == ModeStable && c.modeSwitcher.OnDecision() {
		idx := int(c.statistics.Decisions) % len(c.unassignedCache)
		return c.unassignedCache[idx]
	}
	if c.heuristic != nil {
		chosen := c.heuristic.ChooseVariable(c.unassignedCache, c.assignment)
		if chosen != "" && !c.assignment.IsAssigned(chosen) {
			return chosen
		}
	}
	return c.unassignedCache[0]
}

func (c *CDCLSolver) cacheUnassignedVariables() {
	if c.cacheValid {
		return
	}
	c.unassignedCache = c.unassignedCache[:0]
	for _, variable := range c.cnf.Variables {
		if !c.assignment.IsAssigned(variable) {
			c.unassignedCache = mustAppendScoped(c.activeScope().scratch, c.unassignedCache, variable)
		}
	}
	c.cacheValid = true
}

func (c *CDCLSolver) choosePolarity(variable string) bool {
	// Use enhanced polarity if VSIDS heuristic supports it
	if vsids, ok := c.heuristic.(*VSIDSHeuristic); ok {
		return vsids.GetPreferredPolarity(variable)
	}

	return true // Fallback
}

func (c *CDCLSolver) backtrack(level int) {
	// Use the trail to backtrack
	unassignedVars := c.trail.Backtrack(level)

	// Remove assignments
	for _, variable := range unassignedVars {
		delete(c.assignment, variable)
	}

	// Re-insert unassigned variables into the decision heap
	c.heuristic.OnBacktrack(unassignedVars)

	c.cacheValid = false // Invalidate unassigned cache
	c.decisionLevel = level
}

func (c *CDCLSolver) restart() {
	c.backtrack(0)
	c.reseedRoot()
	c.restartStrategy.OnRestart()
}

func (c *CDCLSolver) deleteClauses() {
	if c.clauseDatabase == nil {
		return
	}
	c.clauseDatabase.PromoteFromRecent(c.conflicts)
	over := c.clauseDatabase.Size() - c.maxLearnedSize
	if over <= 0 {
		return
	}
	for _, clause := range c.deletionCandidates() {
		if over == 0 {
			break
		}
		if clause == nil || len(clause.Literals) <= 1 || c.isReasonClause(clause) {
			continue
		}
		if c.clauseDatabase.RemoveClause(clause) {
			c.removeFromWatchLists(clause)
			clause.Deleted = true
			_ = c.activeScope().FreeClause(clause)
			c.statistics.DeletedClauses++
			over--
		}
	}
}

func (c *CDCLSolver) deletionCandidates() []*Clause {
	type tierAware interface {
		GetDeletionCandidates(*ClauseDatabase, SolverStatistics) []*Clause
	}
	if policy, ok := c.deletionPolicy.(tierAware); ok {
		return policy.GetDeletionCandidates(c.clauseDatabase, c.statistics)
	}
	_, mid, local, _ := c.clauseDatabase.GetTierSlices()
	scratch := c.activeScope().scratch
	candidates := mustAllocSlice[*Clause](scratch, len(mid)+len(local))
	for _, tier := range [...][]*Clause{local, mid} {
		for _, clause := range tier {
			if c.deletionPolicy.ShouldDelete(clause, c.statistics) {
				candidates = append(candidates, clause)
			}
		}
	}
	return candidates
}

func (c *CDCLSolver) isReasonClause(clause *Clause) bool {
	for _, lit := range clause.Literals {
		if c.trail.GetReason(lit.Variable) == clause {
			return true
		}
	}
	return false
}

func (c *CDCLSolver) initializeWatchLists() {
	if c.watchPool != nil {
		_ = c.watchPool.reset()
	}
	c.watchLists = make(map[string][]*WatchedClause)
	for _, clause := range c.cnf.Clauses {
		c.watchClause(clause)
	}
}

func (c *CDCLSolver) watchClause(clause *Clause) {
	if clause == nil || clause.Deleted || clause.IsTautology() || len(clause.Literals) == 0 {
		return
	}
	second := -1
	if len(clause.Literals) > 1 {
		second = 1
	}
	wc := c.allocWatchedClause(clause, 0, second, Literal{})
	c.appendWatch(clause.Literals[0].Variable, wc)
	if second >= 0 {
		c.appendWatch(clause.Literals[second].Variable, wc)
	}
}

func (c *CDCLSolver) initializeHeuristics() {
	// Initialize variable activities
	for _, variable := range c.cnf.Variables {
		c.variableActivity[variable] = 0.0
	}
}

func (c *CDCLSolver) removeFromWatchLists(clause *Clause) {
	for _, lit := range clause.Literals {
		if watchedClauses, exists := c.watchLists[lit.Variable]; exists {
			for i, watchedClause := range watchedClauses {
				if watchedClause.Clause == clause {
					copy(watchedClauses[i:], watchedClauses[i+1:])
					watchedClauses[len(watchedClauses)-1] = nil
					c.watchLists[lit.Variable] = watchedClauses[:len(watchedClauses)-1]
					break
				}
			}
		}
	}
}

// Variable activity management (VSIDS)
func (c *CDCLSolver) bumpVariableActivity(variable string) {
	c.variableActivity[variable] += c.varActivityInc

	// Rescale if activities get too large
	if c.variableActivity[variable] > 1e100 {
		c.rescaleVariableActivities()
	}
}

func (c *CDCLSolver) rescaleVariableActivities() {
	for variable := range c.variableActivity {
		c.variableActivity[variable] *= 1e-100
	}
	c.varActivityInc *= 1e-100
}

func (c *CDCLSolver) decayVariableActivities() {
	c.varActivityInc /= c.varActivityDecay
}

// Interface implementations
func (c *CDCLSolver) AddClause(clause *Clause) (err error) {
	if c.closed || c.cnf == nil {
		return fmt.Errorf("CDCL solver has no active formula")
	}
	if clause == nil || clause.Deleted {
		return nil
	}
	defer recoverClauseAllocation(&err)
	target := c.cnf
	if c.inputCNF != nil {
		target = c.inputCNF
	}
	owned := cnfOwnerScope(target).mustClause(clause.Literals...)
	if err := target.addClauseErr(owned); err != nil {
		return err
	}
	if target != c.cnf {
		return nil
	}
	c.rebuildWatchLists()
	c.reseedRoot()
	return nil
}

func (c *CDCLSolver) GetStatistics() SolverStatistics {
	return c.statistics
}

func (c *CDCLSolver) Reset() {
	c.statistics = SolverStatistics{LBDDistribution: make(map[int]int64)}
	c.assignment = make(Assignment)
	c.trail.Clear()
	if c.watchPool != nil {
		_ = c.watchPool.reset()
	}
	c.watchLists = make(map[string][]*WatchedClause)
	c.decisionLevel = 0
	c.variableActivity = make(map[string]float64)
	c.conflicts = 0
	c.propagationQueue = c.propagationQueue[:0]
	c.queueHead = 0
	c.lbdSum = 0
	c.glueClauseCount = 0
	c.unassignedCache = c.unassignedCache[:0]
	c.cacheValid = false
	c.propagationCache = make(map[string]bool)

	// Reset inprocessing tracking
	c.lastInprocess = 0
	c.inprocessGap = 4000
	c.lastInprocessReduction = 0
	c.lastInprocessCostNs = 0

	c.resetAdvancedState()

	// Reset components
	if c.heuristic != nil {
		c.heuristic.Reset()
	}
	if c.restartStrategy != nil {
		c.restartStrategy.Reset()
	}
	if c.deletionPolicy != nil {
		c.deletionPolicy.Reset()
	}
	if c.analyzer != nil {
		c.analyzer.Reset()
	}
}

// filterIrredundant returns the subset of CNF clauses that are not learned.
// These are the original formula clauses used by WalkSAT. CC=2.
func (c *CDCLSolver) filterIrredundant() []*Clause {
	if c.cnf == nil {
		return nil
	}
	out := mustAllocSlice[*Clause](c.activeScope().scratch, len(c.cnf.Clauses))
	for _, clause := range c.cnf.Clauses {
		if clause != nil && !clause.Deleted && !clause.Learned && !clause.IsTautology() {
			out = append(out, clause)
		}
	}
	return out
}

// assignmentFromWalk converts the WalkSAT best assignment to an Assignment map.
// CC=2.
func (c *CDCLSolver) assignmentFromWalk() Assignment {
	a := make(Assignment, len(c.cnf.Variables))
	for _, name := range c.cnf.Variables {
		a[name] = false
	}
	for i, val := range c.walkSolver.bestValues {
		if val != -1 && i < len(c.walkSolver.varNames) {
			a[c.walkSolver.varNames[i]] = val > 0
		}
	}
	return a
}

func (c *CDCLSolver) resetAdvancedState() {
	// Reset XOR-specific statistics
	c.xorPropagations = 0
	c.xorConflicts = 0
	c.gaussianRuns = 0

	// Reset mode switching
	if c.modeSwitcher != nil {
		c.modeSwitcher.Reset()
	}

	// Reset ILB state
	if c.ilb != nil {
		c.ilb.reimplicationQueue = c.ilb.reimplicationQueue[:0]
		c.ilb.lazyBacktrackLevel = 0

		for k := range c.ilb.reimplicationCache {
			delete(c.ilb.reimplicationCache, k)
		}
		for k := range c.ilb.levelImplicationCount {
			delete(c.ilb.levelImplicationCount, k)
		}
		c.ilb.lastReimplicationCost = 0
	}

	// Reset chronological stats
	if c.chronologicalStats != nil {
		c.chronologicalStats.chronologicalAttempts = 0
		c.chronologicalStats.chronologicalSuccesses = 0
		c.chronologicalStats.recentSuccessRate = 0.5
		c.chronologicalStats.windowIndex = 0
		for i := range c.chronologicalStats.successWindow {
			c.chronologicalStats.successWindow[i] = false
		}
	}
}

func recoverClauseAllocation(err *error) {
	if r := recover(); r != nil {
		if alloc, ok := r.(scopeAllocError); ok {
			*err = alloc.err
			return
		}
		panic(r)
	}
}
