package sat

import (
	"runtime"
	"time"
)

// ModernInprocessor implements state-of-the-art inprocessing techniques
type ModernInprocessor struct {
	scope *AllocScope

	// Core components (will be implemented in subsequent steps)
	vivifier   *ClauseVivifier
	subsumer   *InprocessSubsumption
	eliminator *BoundedVariableElimination
	prober     *FailedLiteralProber

	// Configuration
	config     InprocessConfig
	statistics InprocessStatistics

	// State tracking
	lastInprocess int64 // Last conflict count when inprocessing ran
	inprocessGap  int64 // How often to run inprocessing

	// Performance tracking
	startTime time.Time
}

// NewModernInprocessor creates a new modern inprocessor with default settings
func NewModernInprocessor() *ModernInprocessor {
	return newModernInprocessorWithScope(nil)
}

func newModernInprocessorWithScope(scope *AllocScope) *ModernInprocessor {
	scope = scopeOrDefault(scope)
	return &ModernInprocessor{
		scope:      scope,
		vivifier:   newClauseVivifierWithScope(scope),
		subsumer:   newInprocessSubsumptionWithScope(scope),
		eliminator: newBoundedVariableEliminationWithScope(scope),
		prober:     newFailedLiteralProberWithScope(scope),

		config:       DefaultInprocessConfig(),
		statistics:   InprocessStatistics{},
		inprocessGap: 4000,
	}
}

// NewModernInprocessorWithConfig creates inprocessor with custom configuration
func NewModernInprocessorWithConfig(config InprocessConfig) *ModernInprocessor {
	inprocessor := NewModernInprocessor()
	inprocessor.config = config
	inprocessor.inprocessGap = config.InprocessGap
	return inprocessor
}

// Name returns the inprocessor name
func (m *ModernInprocessor) Name() string {
	return "ModernInprocessor"
}

// Inprocess performs comprehensive inprocessing at decision level 0
func (m *ModernInprocessor) Inprocess(cnf *CNF, assignment Assignment, level int) (*InprocessResult, error) {
	defer runtime.KeepAlive(cnf)
	result := &InprocessResult{}
	if cnf == nil || level != 0 {
		return result, nil
	}
	m.startTime = time.Now()
	m.statistics.InprocessRuns++
	m.runClauseInprocessing(cnf, result)
	if m.config.EnableVariableElim && m.eliminator != nil {
		start := time.Now()
		result.VariablesEliminated = m.eliminator.EliminateVariables(cnf, assignment)
		m.statistics.VariablesEliminated += int64(result.VariablesEliminated)
		m.statistics.TimeInVariableElim += time.Since(start).Nanoseconds()
	}
	m.runProbing(cnf, assignment, result)
	m.statistics.TotalInprocessTime += time.Since(m.startTime).Nanoseconds()
	result.FormulaReduced = result.FormulaReduced || result.ClausesRemoved+result.ClausesStrengthened+
		result.VariablesEliminated+result.UnitsLearned > 0
	return result, nil
}

func (m *ModernInprocessor) runClauseInprocessing(cnf *CNF, result *InprocessResult) {
	if m.config.EnableVivification && m.vivifier != nil {
		start := time.Now()
		for _, clause := range cnf.Clauses {
			if m.vivifier.vivifyInFormula(cnf, clause) {
				result.VivificationsApplied++
			}
		}
		m.statistics.ClausesVivified += int64(result.VivificationsApplied)
		m.statistics.TimeInVivification += time.Since(start).Nanoseconds()
		result.ClausesStrengthened = result.VivificationsApplied
	}
	if m.config.EnableSubsumption && m.subsumer != nil {
		start := time.Now()
		before := m.subsumer.selfSubsumptions
		total := m.SubsumeAndStrengthen(cnf)
		strengthened := int(m.subsumer.selfSubsumptions - before)
		result.SubsumptionsFound = total - strengthened
		result.ClausesRemoved = result.SubsumptionsFound
		result.ClausesStrengthened += strengthened
		m.statistics.TimeInSubsumption += time.Since(start).Nanoseconds()
	}
}

func (m *ModernInprocessor) runProbing(cnf *CNF, assignment Assignment, result *InprocessResult) {
	if !m.config.EnableFailedLitProbing || m.prober == nil {
		return
	}
	start := time.Now()
	before := len(cnf.Clauses)
	units := m.prober.ProbeFailedLiterals(cnf, assignment)
	result.FailedLiteralsFound = len(units)
	result.UnitsLearned = len(units)
	// Hyper-binary resolution can add clauses even when it finds no units.
	result.FormulaReduced = len(cnf.Clauses) != before
	m.statistics.TimeInFailedLitProbing += time.Since(start).Nanoseconds()
}

// VivifyClauses applies clause vivification to strengthen clauses
func (m *ModernInprocessor) VivifyClauses(clauses []*Clause, assignment Assignment) int {
	if m.vivifier == nil {
		return 0
	}

	vivifiedCount := 0

	// Only vivify learned clauses and long original clauses
	for _, clause := range clauses {
		if clause == nil || clause.Deleted || len(clause.Literals) <= 1 {
			continue // Skip unit and empty clauses
		}

		// Prioritize learned clauses or long original clauses
		if clause.Learned || len(clause.Literals) > 5 {
			if m.vivifier.VivifyClause(clause, assignment) {
				vivifiedCount++
				m.statistics.ClausesVivified++
			}
		}
	}

	return vivifiedCount
}

// EliminateVariables applies bounded variable elimination
func (m *ModernInprocessor) EliminateVariables(variables []string, cnf *CNF) int {
	if m.eliminator == nil {
		return 0
	}

	// Create a temporary assignment (empty for inprocessing)
	assignment := make(Assignment)

	eliminatedCount := m.eliminator.EliminateVariables(cnf, assignment)

	// Update statistics
	m.statistics.VariablesEliminated += int64(eliminatedCount)

	return eliminatedCount
}

// ProbeFailedLiterals applies failed literal probing
func (m *ModernInprocessor) ProbeFailedLiterals(literals []Literal, cnf *CNF) []Literal {
	if m.prober == nil {
		return []Literal{}
	}

	// Create a temporary assignment for probing
	assignment := make(Assignment)

	return m.prober.ProbeFailedLiterals(cnf, assignment)
}

// SubsumeAndStrengthen applies subsumption and strengthening to reduce CNF size
func (m *ModernInprocessor) SubsumeAndStrengthen(cnf *CNF) int {
	if m.subsumer == nil {
		return 0
	}

	subsumptionCount := m.subsumer.FindAndRemoveSubsumed(cnf)

	// Update statistics
	m.statistics.ClausesSubsumed += int64(subsumptionCount)

	return subsumptionCount
}

// Configuration and lifecycle methods

// Configure updates the inprocessor configuration
func (m *ModernInprocessor) Configure(config InprocessConfig) {
	m.config = config
	m.inprocessGap = config.InprocessGap
}

// GetStatistics returns current inprocessing statistics
func (m *ModernInprocessor) GetStatistics() InprocessStatistics {
	return m.statistics
}

// Reset clears all inprocessor state
func (m *ModernInprocessor) Reset() {
	m.statistics = InprocessStatistics{}
	m.lastInprocess = 0
}

// Helper methods

// ShouldRunInprocessing determines if inprocessing should run based on config
func (m *ModernInprocessor) ShouldRunInprocessing(conflicts int64) bool {
	return conflicts > 0 &&
		conflicts >= m.lastInprocess+m.inprocessGap
}

// OnInprocessingCompleted updates tracking after inprocessing runs
func (m *ModernInprocessor) OnInprocessingCompleted(conflicts int64) {
	m.lastInprocess = conflicts
}

// ClauseVivifier implements modern clause vivification with optimizations
type ClauseVivifier struct {
	scope *AllocScope
	// Configuration
	maxClauseSize int
	maxTries      int
	useUnitProp   bool
	useSATSolver  bool

	// Statistics
	vivified     int64
	strengthened int64

	// Temporary solver for checking clause satisfiability
	tempSolver Solver

	// Performance optimizations
	literalCache   map[string]bool
	candidateCache []Literal
}

// NewClauseVivifier creates a new clause vivifier with default settings
func NewClauseVivifier() *ClauseVivifier {
	return newClauseVivifierWithScope(nil)
}

func newClauseVivifierWithScope(scope *AllocScope) *ClauseVivifier {
	return &ClauseVivifier{
		scope:         scopeOrDefault(scope),
		maxClauseSize: 20, // Only vivify clauses up to this size
		maxTries:      3,  // Maximum vivification attempts per clause
		useUnitProp:   true,
		useSATSolver:  false, // Use lightweight unit propagation by default

		tempSolver:   NewDPLLSolver(), // Use DPLL for temp solving
		literalCache: make(map[string]bool),
	}
}

// NewClauseVivifierWithConfig creates vivifier with custom settings
func NewClauseVivifierWithConfig(maxSize, maxTries int, useSolver bool) *ClauseVivifier {
	v := NewClauseVivifier()
	v.maxClauseSize = maxSize
	v.maxTries = maxTries
	v.useSATSolver = useSolver
	if useSolver {
		v.tempSolver = NewCDCLSolver() // Use CDCL for more complex cases
	}
	return v
}

// VivifyClause attempts to strengthen a single clause by removing unnecessary literals
func (cv *ClauseVivifier) VivifyClause(clause *Clause, _ Assignment) bool {
	// Without the rest of the formula only duplicate literals can be removed.
	return cv.strengthen(clause, scopeOrDefault(nil), func(original *Clause, reduced []Literal) bool {
		return literalsSubsumedBy(original.Literals, reduced)
	})
}

func (cv *ClauseVivifier) vivifyInFormula(cnf *CNF, clause *Clause) bool {
	return cv.strengthen(clause, cnfOwnerScope(cnf), func(original *Clause, reduced []Literal) bool {
		assumptions, consistent := falsifyLiterals(reduced, nil)
		return !consistent || propagateUnits(cnf.Clauses, original, assumptions, 10, nil) != nil
	})
}

func (cv *ClauseVivifier) strengthen(clause *Clause, owner *AllocScope, implied func(*Clause, []Literal) bool) bool {
	if clause == nil || clause.Deleted || clause.IsTautology() || len(clause.Literals) > cv.maxClauseSize {
		return false
	}
	changed := false
	for tries := 0; tries < cv.maxTries && len(clause.Literals) > 1; tries++ {
		if !cv.strengthenOnce(clause, owner, implied) {
			break
		}
		changed = true
	}
	if changed {
		cv.strengthened++
		cv.vivified++
	}
	return changed
}

func (cv *ClauseVivifier) strengthenOnce(clause *Clause, owner *AllocScope, implied func(*Clause, []Literal) bool) bool {
	lits := clause.Literals
	buf := mustAllocSliceLen[Literal](scopeOrDefault(cv.scope).scratch, len(lits)-1)
	for i := range lits {
		copy(buf, lits[:i])
		copy(buf[i:], lits[i+1:])
		if implied(clause, buf) {
			replaceClauseLiterals(clause, owner, buf)
			return true
		}
	}
	return false
}

func replaceClauseLiterals(clause *Clause, owner *AllocScope, literals []Literal) {
	cloned, err := owner.cloneLiterals(literals)
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	clause.Literals = cloned
}

func falsifyLiterals(literals []Literal, base Assignment) (Assignment, bool) {
	a := base.Clone()
	for _, lit := range literals {
		if val, assigned := a[lit.Variable]; assigned && val != lit.Negated {
			return nil, false
		}
		a[lit.Variable] = lit.Negated
	}
	return a, true
}

// canRemoveLiteral checks if a literal can be removed from a clause
// This is the core of vivification - we check if the clause remains "strong enough"
// without this literal
func (cv *ClauseVivifier) canRemoveLiteral(clause *Clause, literalIndex int, assignment Assignment) bool {
	if literalIndex >= len(clause.Literals) {
		return false
	}

	// Create test clause without this literal
	testLiterals := mustAllocSlice[Literal](scopeOrDefault(cv.scope).scratch, len(clause.Literals)-1)
	for i, lit := range clause.Literals {
		if i != literalIndex {
			testLiterals = append(testLiterals, lit)
		}
	}

	if len(testLiterals) == 0 {
		return false // Can't remove the last literal
	}

	// Check if the reduced clause can be falsified
	// If it can't be falsified, then the removed literal was redundant
	return cv.testClauseStrength(testLiterals, assignment)
}

// testClauseStrength checks if a reduced clause is "strong enough"
// Returns true if the literal can be removed (clause remains strong)
func (cv *ClauseVivifier) testClauseStrength(literals []Literal, assignment Assignment) bool {
	if cv.useUnitProp {
		return cv.testWithUnitPropagation(literals, assignment)
	} else {
		return cv.testWithSATSolver(literals, assignment)
	}
}

// testWithUnitPropagation uses lightweight unit propagation to test clause strength
func (cv *ClauseVivifier) testWithUnitPropagation(literals []Literal, assignment Assignment) bool {
	_, consistent := falsifyLiterals(literals, assignment)
	return !consistent
}

// performUnitPropagation performs unit propagation and returns true if conflict found
func (cv *ClauseVivifier) performUnitPropagation(cnf *CNF, assignment Assignment) bool {
	return propagateUnits(cnf.Clauses, nil, assignment, 100, nil) != nil
}

func propagateUnits(clauses []*Clause, excluded *Clause, a Assignment, rounds int, onUnit func(Literal)) *Clause {
	for range rounds {
		changed := false
		for _, clause := range clauses {
			if skipPropagationClause(clause, excluded) {
				continue
			}
			unit, open := clausePropagation(clause, a)
			if open == 0 {
				return clause
			}
			if open == 1 {
				a[unit.Variable] = !unit.Negated
				if onUnit != nil {
					onUnit(unit)
				}
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return nil
}

func clausePropagation(clause *Clause, a Assignment) (Literal, int) {
	var unit Literal
	open := 0
	for _, lit := range clause.Literals {
		value, assigned := a[lit.Variable]
		if !assigned {
			if open == 0 || !lit.Equals(unit) {
				unit = lit
				open++
			}
		} else if value != lit.Negated {
			return Literal{}, 2
		}
	}
	return unit, open
}

// testWithSATSolver uses a full SAT solver to test clause strength (more expensive but complete)
func (cv *ClauseVivifier) testWithSATSolver(literals []Literal, assignment Assignment) bool {
	// A conjunction of unit assumptions is satisfiable exactly when
	// no variable is required to take both values.
	return cv.testWithUnitPropagation(literals, assignment)
}

// getUnassignedLiterals returns literals in clause that are not yet assigned
func (cv *ClauseVivifier) getUnassignedLiterals(clause *Clause, assignment Assignment) []Literal {
	cv.candidateCache = cv.candidateCache[:0] // Reuse slice

	for _, lit := range clause.Literals {
		if !assignment.IsAssigned(lit.Variable) {
			cv.candidateCache = append(cv.candidateCache, lit)
		}
	}

	return cv.candidateCache
}

// GetStatistics returns vivification statistics
func (cv *ClauseVivifier) GetStatistics() map[string]int64 {
	return map[string]int64{
		"vivified":     cv.vivified,
		"strengthened": cv.strengthened,
	}
}

// Reset clears vivifier statistics
func (cv *ClauseVivifier) Reset() {
	cv.vivified = 0
	cv.strengthened = 0
	cv.literalCache = make(map[string]bool)
	cv.candidateCache = cv.candidateCache[:0]
	if cv.tempSolver != nil {
		cv.tempSolver.Reset()
	}
}

// InprocessSubsumption implements efficient subsumption and self-subsumption during search
type InprocessSubsumption struct {
	scope *AllocScope
	// Configuration
	maxClauseSize         int
	maxSubsumptionTries   int
	enableSelfSubsumption bool

	// Statistics
	subsumptions        int64
	selfSubsumptions    int64
	strengthenedClauses int64

	// Performance optimizations
	literalOccurrence     map[string][]*Clause // Literal -> clauses containing it
	subsumptionCandidates []SubsumptionPair
	processed             map[int]bool // Clause ID -> processed
}

// SubsumptionPair represents a potential subsumption relationship
type SubsumptionPair struct {
	Subsumer *Clause
	Subsumed *Clause
	Strength int // Number of literals difference (lower = stronger subsumption)
}

// NewInprocessSubsumption creates a new subsumption engine
func NewInprocessSubsumption() *InprocessSubsumption {
	return newInprocessSubsumptionWithScope(nil)
}

func newInprocessSubsumptionWithScope(scope *AllocScope) *InprocessSubsumption {
	return &InprocessSubsumption{
		scope:                 scopeOrDefault(scope),
		maxClauseSize:         30,   // Only check clauses up to this size
		maxSubsumptionTries:   1000, // Limit subsumption attempts
		enableSelfSubsumption: true,

		literalOccurrence: make(map[string][]*Clause),
		processed:         make(map[int]bool),
	}
}

// NewInprocessSubsumptionWithConfig creates subsumption engine with custom settings
func NewInprocessSubsumptionWithConfig(maxSize, maxTries int, enableSelf bool) *InprocessSubsumption {
	s := NewInprocessSubsumption()
	s.maxClauseSize = maxSize
	s.maxSubsumptionTries = maxTries
	s.enableSelfSubsumption = enableSelf
	return s
}

// FindAndRemoveSubsumed finds and removes subsumed clauses from CNF
func (is *InprocessSubsumption) FindAndRemoveSubsumed(cnf *CNF) int {
	defer runtime.KeepAlive(cnf)
	if len(cnf.Clauses) == 0 {
		return 0
	}

	// Build occurrence lists for efficient subsumption checking
	is.buildOccurrenceLists(cnf.Clauses)

	subsumptionCount := 0
	attempts := 0

	// Find subsumption candidates
	candidates := is.findSubsumptionCandidates(cnf.Clauses)

	// Process candidates in order of strength (strongest first)
	for _, candidate := range candidates {
		if attempts >= is.maxSubsumptionTries {
			break
		}
		attempts++

		if is.checkSubsumption(candidate.Subsumer, candidate.Subsumed) {
			// Mark subsumed clause for removal
			is.markForRemoval(cnf, candidate.Subsumed)
			subsumptionCount++
			is.subsumptions++
		}
	}

	// Perform self-subsumption if enabled
	if is.enableSelfSubsumption {
		selfSubsumed := is.performSelfSubsumption(cnf)
		subsumptionCount += selfSubsumed
	}

	// Actually remove marked clauses
	is.removeMarkedClauses(cnf)

	return subsumptionCount
}

// buildOccurrenceLists creates efficient lookup structure for subsumption
func (is *InprocessSubsumption) buildOccurrenceLists(clauses []*Clause) {
	// Clear previous occurrence lists
	for k := range is.literalOccurrence {
		delete(is.literalOccurrence, k)
	}

	// Build new occurrence lists
	for _, clause := range clauses {
		if clause == nil || len(clause.Literals) == 0 {
			continue
		}

		// Skip very large clauses for performance
		if len(clause.Literals) > is.maxClauseSize {
			continue
		}

		for _, lit := range clause.Literals {
			key := is.literalKey(lit)
			is.literalOccurrence[key] = append(is.literalOccurrence[key], clause)
		}
	}
}

// findSubsumptionCandidates identifies potential subsumption relationships
func (is *InprocessSubsumption) findSubsumptionCandidates(clauses []*Clause) []SubsumptionPair {
	is.subsumptionCandidates = is.subsumptionCandidates[:0]
	for _, clause := range clauses {
		if is.eligibleSubsumer(clause) {
			is.addSubsumptionCandidates(clause)
		}
	}
	is.sortCandidatesByStrength()
	return is.subsumptionCandidates
}

func (is *InprocessSubsumption) eligibleSubsumer(clause *Clause) bool {
	return clause != nil && !clause.Deleted && len(clause.Literals) > 0 && len(clause.Literals) <= is.maxClauseSize/2
}

func (is *InprocessSubsumption) addSubsumptionCandidates(clause *Clause) {
	for _, other := range is.findCandidatesForClause(clause, nil) {
		if other != clause && !other.Deleted && len(clause.Literals) < len(other.Literals) {
			pair := SubsumptionPair{Subsumer: clause, Subsumed: other, Strength: len(other.Literals) - len(clause.Literals)}
			is.subsumptionCandidates = append(is.subsumptionCandidates, pair)
		}
	}
}

// findCandidatesForClause finds clauses that might be subsumed by the given clause
func (is *InprocessSubsumption) findCandidatesForClause(clause *Clause, _ []*Clause) []*Clause {
	if len(clause.Literals) == 0 {
		return nil
	}
	// Full subset checking at the call site makes one occurrence list
	// sufficient. Pick the shortest list to bound the candidate scan.
	candidates := is.literalOccurrence[is.literalKey(clause.Literals[0])]
	for _, lit := range clause.Literals[1:] {
		others := is.literalOccurrence[is.literalKey(lit)]
		if len(others) < len(candidates) {
			candidates = others
		}
	}
	return candidates
}

// checkSubsumption verifies if clause1 actually subsumes clause2
func (is *InprocessSubsumption) checkSubsumption(subsumer, subsumed *Clause) bool {
	if subsumer == nil || subsumed == nil || subsumer.Deleted || subsumed.Deleted || subsumer == subsumed {
		return false
	}
	return literalsSubsumedBy(subsumer.Literals, subsumed.Literals)
}

func literalsSubsumedBy(subset, superset []Literal) bool {
	for _, lit := range subset {
		if !containsLiteral(superset, lit) {
			return false
		}
	}
	return true
}

func containsLiteral(lits []Literal, target Literal) bool {
	for _, lit := range lits {
		if lit.Equals(target) {
			return true
		}
	}
	return false
}

// performSelfSubsumption performs self-subsumption resolution
// This strengthens clauses by removing literals through resolution
func (is *InprocessSubsumption) performSelfSubsumption(cnf *CNF) int {
	count := 0
	for i, left := range cnf.Clauses {
		if !canStrengthen(left) {
			continue
		}
		for _, right := range cnf.Clauses[i+1:] {
			if !canStrengthen(right) || left == right {
				continue
			}
			if is.trySelfSubsumption(cnf, left, right) {
				count++
			}
			if is.trySelfSubsumption(cnf, right, left) {
				count++
			}
		}
	}
	is.selfSubsumptions += int64(count)
	return count
}

func canStrengthen(clause *Clause) bool {
	return clause != nil && !clause.Deleted && len(clause.Literals) > 1 && !clause.IsTautology()
}

// trySelfSubsumption attempts to strengthen clause1 using clause2
func (is *InprocessSubsumption) trySelfSubsumption(cnf *CNF, target, support *Clause) bool {
	for _, pivot := range target.Literals {
		if !selfSubsumes(target, support, pivot) {
			continue
		}
		lits := mustAllocSlice[Literal](scopeOrDefault(is.scope).scratch, len(target.Literals)-1)
		for _, lit := range target.Literals {
			if !lit.Equals(pivot) {
				lits = append(lits, lit)
			}
		}
		replaceClauseLiterals(target, cnfOwnerScope(cnf), lits)
		is.strengthenedClauses++
		return true
	}
	return false
}

func selfSubsumes(target, support *Clause, pivot Literal) bool {
	negated := pivot.Negate()
	if !support.Contains(negated) || support.Contains(pivot) {
		return false
	}
	for _, lit := range support.Literals {
		if !lit.Equals(negated) && !target.Contains(lit) {
			return false
		}
	}
	return true
}

// Helper methods

func (is *InprocessSubsumption) sortCandidatesByStrength() {
	// Sort by strength (ascending - stronger subsumptions first)
	for i := 0; i < len(is.subsumptionCandidates)-1; i++ {
		for j := i + 1; j < len(is.subsumptionCandidates); j++ {
			if is.subsumptionCandidates[i].Strength > is.subsumptionCandidates[j].Strength {
				is.subsumptionCandidates[i], is.subsumptionCandidates[j] =
					is.subsumptionCandidates[j], is.subsumptionCandidates[i]
			}
		}
	}
}

func (is *InprocessSubsumption) markForRemoval(cnf *CNF, clause *Clause) {
	clause.Deleted = true
}

func compactCNFClausesInPlace(cnf *CNF) {
	if cnf == nil {
		return
	}
	dst := cnf.Clauses[:0]
	for _, clause := range cnf.Clauses {
		if clause != nil && !clause.Deleted {
			dst = append(dst, clause)
		}
	}
	clear(cnf.Clauses[len(dst):])
	cnf.Clauses = dst

	// A removed clause can still be referenced by the caller or a reason.
	// Slot reclamation belongs to the allocating scope.
	roots := cnf.foreignClauses[:0]
	for _, clause := range cnf.foreignClauses {
		if !clause.Deleted {
			roots = append(roots, clause)
		}
	}
	clear(cnf.foreignClauses[len(roots):])
	cnf.foreignClauses = roots
}

func compactCNFVariablesInPlace(cnf *CNF, eliminated map[string]bool) {
	if cnf == nil || len(eliminated) == 0 {
		return
	}
	variableSet := make(map[string]bool)
	for _, clause := range cnf.Clauses {
		for _, lit := range clause.Literals {
			variableSet[lit.Variable] = true
		}
	}
	varDst := cnf.Variables[:0]
	seen := make(map[string]bool, len(variableSet))
	for _, variable := range cnf.Variables {
		if (!eliminated[variable] || variableSet[variable]) && !seen[variable] {
			varDst = append(varDst, variable)
			seen[variable] = true
		}
	}
	clear(cnf.Variables[len(varDst):])
	cnf.Variables = varDst
}

func (is *InprocessSubsumption) removeMarkedClauses(cnf *CNF) {
	compactCNFClausesInPlace(cnf)
}

func (is *InprocessSubsumption) literalKey(lit Literal) string {
	if lit.Negated {
		return "-" + lit.Variable
	}
	return "+" + lit.Variable
}

// GetStatistics returns subsumption statistics
func (is *InprocessSubsumption) GetStatistics() map[string]int64 {
	return map[string]int64{
		"subsumptions":        is.subsumptions,
		"selfSubsumptions":    is.selfSubsumptions,
		"strengthenedClauses": is.strengthenedClauses,
	}
}

// Reset clears subsumption state
func (is *InprocessSubsumption) Reset() {
	is.subsumptions = 0
	is.selfSubsumptions = 0
	is.strengthenedClauses = 0

	for k := range is.literalOccurrence {
		delete(is.literalOccurrence, k)
	}

	is.subsumptionCandidates = is.subsumptionCandidates[:0]

	for k := range is.processed {
		delete(is.processed, k)
	}
}

// BoundedVariableElimination implements efficient bounded variable elimination
type BoundedVariableElimination struct {
	scope *AllocScope
	// Configuration
	maxResolventSize    int     // Maximum size of resolvent clauses
	maxResolvents       int     // Maximum resolvents per variable
	maxEliminationTries int     // Maximum elimination attempts
	costThreshold       float64 // Cost threshold for elimination

	// Statistics
	eliminatedVars   int64
	resolvedClauses  int64
	addedResolvents  int64
	skippedVariables int64

	// Performance optimizations
	positiveOccurrence map[string][]*Clause // Variable -> positive clauses
	negativeOccurrence map[string][]*Clause // Variable -> negative clauses
	eliminationQueue   []EliminationCandidate
	substitutions      map[string][]Literal // Variable -> equivalent literals

	// Temporary storage for resolution
	resolutionCache  []ResolventClause
	processedClauses map[int]bool
}

// EliminationCandidate represents a variable candidate for elimination
type EliminationCandidate struct {
	Variable string
	Cost     float64 // Cost of eliminating this variable
	PosCount int     // Number of positive occurrences
	NegCount int     // Number of negative occurrences
	Priority int     // Priority for elimination (lower = higher priority)
}

// ResolventClause represents a clause generated during resolution
type ResolventClause struct {
	Literals  []Literal
	SourcePos *Clause // Source positive clause
	SourceNeg *Clause // Source negative clause
	Redundant bool    // True if this resolvent is redundant
}

// NewBoundedVariableElimination creates a new variable elimination engine
func NewBoundedVariableElimination() *BoundedVariableElimination {
	return newBoundedVariableEliminationWithScope(nil)
}

func newBoundedVariableEliminationWithScope(scope *AllocScope) *BoundedVariableElimination {
	return &BoundedVariableElimination{
		scope:               scopeOrDefault(scope),
		maxResolventSize:    16,  // Conservative limit to prevent explosion
		maxResolvents:       100, // Maximum resolvents per variable
		maxEliminationTries: 500, // Limit total elimination attempts
		costThreshold:       2.0, // Only eliminate if cost < threshold

		positiveOccurrence: make(map[string][]*Clause),
		negativeOccurrence: make(map[string][]*Clause),
		substitutions:      make(map[string][]Literal),
		processedClauses:   make(map[int]bool),
	}
}

// NewBoundedVariableEliminationWithConfig creates elimination engine with custom settings
func NewBoundedVariableEliminationWithConfig(maxSize, maxResolvents int, threshold float64) *BoundedVariableElimination {
	ve := NewBoundedVariableElimination()
	ve.maxResolventSize = maxSize
	ve.maxResolvents = maxResolvents
	ve.costThreshold = threshold
	return ve
}

// EliminateVariables performs bounded variable elimination on the CNF
func (bve *BoundedVariableElimination) EliminateVariables(cnf *CNF, assignment Assignment) int {
	defer runtime.KeepAlive(cnf)
	if len(cnf.Clauses) == 0 {
		return 0
	}

	// Build occurrence lists for all variables
	bve.buildOccurrenceLists(cnf.Clauses)

	// Find elimination candidates and rank them by cost
	candidates := bve.findEliminationCandidates(cnf.Variables, assignment)

	eliminated := make(map[string]bool)
	attempts := 0

	// Process candidates in order of elimination cost (lowest first)
	for _, candidate := range candidates {
		if attempts >= bve.maxEliminationTries {
			break
		}
		attempts++

		// Check if variable is still eliminable (may have been affected by previous eliminations)
		if !bve.isEliminable(candidate.Variable, cnf, assignment) {
			bve.skippedVariables++
			continue
		}

		// Calculate actual elimination cost
		actualCost := bve.calculateEliminationCost(candidate.Variable)
		if actualCost > bve.costThreshold {
			bve.skippedVariables++
			continue
		}

		// Perform the elimination
		if bve.eliminateVariable(candidate.Variable, cnf) {
			eliminated[candidate.Variable] = true
			bve.eliminatedVars++
		} else {
			bve.skippedVariables++
		}
	}

	// Clean up eliminated variable references
	bve.cleanupEliminatedVariables(cnf, eliminated)

	return len(eliminated)
}

// eliminateVariable performs the actual elimination of a variable
func (bve *BoundedVariableElimination) eliminateVariable(variable string, cnf *CNF) bool {
	pos := bve.activeOccurrences(bve.positiveOccurrence[variable])
	neg := bve.activeOccurrences(bve.negativeOccurrence[variable])
	if len(pos) == 0 || len(neg) == 0 {
		bve.eliminatePureVariable(variable, cnf)
		return true
	}
	resolvents := bve.generateResolvents(pos, neg, variable)
	if !bve.withinResolventLimits(resolvents) {
		return false
	}
	bve.addResolvents(cnf, variable, bve.filterRedundantResolvents(resolvents))
	bve.resolvedClauses += int64(len(pos) + len(neg))
	return true
}

func (bve *BoundedVariableElimination) activeOccurrences(clauses []*Clause) []*Clause {
	active := mustAllocSlice[*Clause](scopeOrDefault(bve.scope).scratch, len(clauses))
	for _, clause := range clauses {
		if !clause.Deleted {
			active = append(active, clause)
		}
	}
	return active
}

func (bve *BoundedVariableElimination) withinResolventLimits(resolvents []ResolventClause) bool {
	if len(resolvents) > bve.maxResolvents {
		return false
	}
	for _, resolvent := range resolvents {
		if len(resolvent.Literals) > bve.maxResolventSize {
			return false
		}
	}
	return true
}

func (bve *BoundedVariableElimination) addResolvents(cnf *CNF, variable string, resolvents []ResolventClause) {
	owner := cnfOwnerScope(cnf)
	added := mustAllocSlice[*Clause](scopeOrDefault(bve.scope).scratch, len(resolvents))
	for _, resolvent := range resolvents {
		clause := owner.mustClause(resolvent.Literals...)
		cnf.AddClause(clause)
		added = append(added, clause)
		bve.addedResolvents++
	}
	// Record new occurrences after removing the old ones for the pivot.
	for _, clause := range bve.positiveOccurrence[variable] {
		clause.Deleted = true
	}
	for _, clause := range bve.negativeOccurrence[variable] {
		clause.Deleted = true
	}
	bve.updateOccurrenceListsAfterElimination(variable, added)
}

// generateResolvents creates all possible resolvents between positive and negative occurrences
func (bve *BoundedVariableElimination) generateResolvents(posOccurrences, negOccurrences []*Clause, variable string) []ResolventClause {
	bve.resolutionCache = bve.resolutionCache[:0] // Reuse slice

	for _, posClause := range posOccurrences {
		for _, negClause := range negOccurrences {
			resolvent := bve.resolveClausesPair(posClause, negClause, variable)
			if resolvent != nil {
				bve.resolutionCache = append(bve.resolutionCache, *resolvent)
			}
		}
	}

	return bve.resolutionCache
}

// resolveClausesPair performs resolution between two clauses on the given variable
func (bve *BoundedVariableElimination) resolveClausesPair(posClause, negClause *Clause, variable string) *ResolventClause {
	lits := mustAllocSlice[Literal](scopeOrDefault(bve.scope).scratch, len(posClause.Literals)+len(negClause.Literals))
	for _, clause := range [...]*Clause{posClause, negClause} {
		for _, lit := range clause.Literals {
			if lit.Variable == variable || containsLiteral(lits, lit) {
				continue
			}
			if containsLiteral(lits, lit.Negate()) {
				return nil
			}
			lits = append(lits, lit)
		}
	}
	return &ResolventClause{Literals: lits, SourcePos: posClause, SourceNeg: negClause}
}

// filterRedundantResolvents removes redundant clauses from the resolvent set
func (bve *BoundedVariableElimination) filterRedundantResolvents(resolvents []ResolventClause) []ResolventClause {
	out := mustAllocSlice[ResolventClause](scopeOrDefault(bve.scope).scratch, len(resolvents))
	for i, resolvent := range resolvents {
		if !bve.isRedundantResolvent(resolvents, i) {
			out = append(out, resolvent)
		}
	}
	return out
}

func (bve *BoundedVariableElimination) isRedundantResolvent(resolvents []ResolventClause, index int) bool {
	lits := resolvents[index].Literals
	for i, other := range resolvents {
		if i == index || len(other.Literals) > len(lits) {
			continue
		}
		if len(other.Literals) == len(lits) && i > index {
			continue
		}
		if literalsSubsumedBy(other.Literals, lits) {
			return true
		}
	}
	return false
}

// resolventSubsumes checks if one set of literals subsumes another
func (bve *BoundedVariableElimination) resolventSubsumes(literals1, literals2 []Literal) bool {
	return literalsSubsumedBy(literals1, literals2)
}

// buildOccurrenceLists creates efficient lookup structures for variable elimination
func (bve *BoundedVariableElimination) buildOccurrenceLists(clauses []*Clause) {
	// Clear previous occurrence lists
	for k := range bve.positiveOccurrence {
		delete(bve.positiveOccurrence, k)
	}
	for k := range bve.negativeOccurrence {
		delete(bve.negativeOccurrence, k)
	}

	// Build new occurrence lists
	for _, clause := range clauses {
		if clause == nil || clause.Deleted || clause.IsTautology() {
			continue
		}

		bve.indexEliminationClause(clause)
	}
}

func (bve *BoundedVariableElimination) indexEliminationClause(clause *Clause) {
	for _, lit := range clause.Literals {
		if lit.Negated {
			bve.negativeOccurrence[lit.Variable] = append(bve.negativeOccurrence[lit.Variable], clause)
		} else {
			bve.positiveOccurrence[lit.Variable] = append(bve.positiveOccurrence[lit.Variable], clause)
		}
	}
}

// findEliminationCandidates identifies variables suitable for elimination
func (bve *BoundedVariableElimination) findEliminationCandidates(variables []string, assignment Assignment) []EliminationCandidate {
	bve.eliminationQueue = bve.eliminationQueue[:0] // Reuse slice

	for _, variable := range variables {
		// Skip assigned variables
		if assignment.IsAssigned(variable) {
			continue
		}

		posOccurrences := bve.positiveOccurrence[variable]
		negOccurrences := bve.negativeOccurrence[variable]

		posCount := len(posOccurrences)
		negCount := len(negOccurrences)

		// Skip variables that don't occur or occur only in one polarity
		if posCount == 0 || negCount == 0 {
			continue
		}

		// Calculate elimination cost (number of resolvents that would be created)
		cost := bve.calculateEliminationCost(variable)

		// Only consider variables with reasonable elimination cost
		if cost <= bve.costThreshold {
			candidate := EliminationCandidate{
				Variable: variable,
				Cost:     cost,
				PosCount: posCount,
				NegCount: negCount,
				Priority: bve.calculatePriority(posCount, negCount, cost),
			}
			bve.eliminationQueue = append(bve.eliminationQueue, candidate)
		} else {
			bve.skippedVariables++
		}
	}

	// Sort candidates by cost (ascending - cheaper eliminations first)
	bve.sortCandidatesByCost()

	return bve.eliminationQueue
}

// calculateEliminationCost estimates the cost of eliminating a variable
func (bve *BoundedVariableElimination) calculateEliminationCost(variable string) float64 {
	posOccurrences := bve.positiveOccurrence[variable]
	negOccurrences := bve.negativeOccurrence[variable]

	posCount := len(posOccurrences)
	negCount := len(negOccurrences)

	if posCount == 0 || negCount == 0 {
		return 0.0 // No cost if variable is pure
	}

	// Basic cost: number of resolvents that would be created
	baseResolvents := posCount * negCount

	// Subtract the clauses that would be removed
	clausesRemoved := posCount + negCount

	// Net cost (positive means growth, negative means reduction)
	netCost := float64(baseResolvents - clausesRemoved)

	// Add penalty for creating large clauses
	sizePenalty := bve.calculateSizePenalty(posOccurrences, negOccurrences)

	return netCost + sizePenalty
}

// calculateSizePenalty penalizes eliminations that would create very large clauses
func (bve *BoundedVariableElimination) calculateSizePenalty(posOccurrences, negOccurrences []*Clause) float64 {
	penalty := 0.0

	// Estimate average resolvent size
	avgPosSize := 0.0
	for _, clause := range posOccurrences {
		avgPosSize += float64(len(clause.Literals) - 1) // -1 for eliminated variable
	}
	if len(posOccurrences) > 0 {
		avgPosSize /= float64(len(posOccurrences))
	}

	avgNegSize := 0.0
	for _, clause := range negOccurrences {
		avgNegSize += float64(len(clause.Literals) - 1) // -1 for eliminated variable
	}
	if len(negOccurrences) > 0 {
		avgNegSize /= float64(len(negOccurrences))
	}

	avgResolventSize := avgPosSize + avgNegSize

	// Penalize if expected resolvent size is large
	if avgResolventSize > 8 {
		penalty += (avgResolventSize - 8) * 0.5
	}

	// Heavy penalty if any resolvent would exceed maximum size
	for _, posClause := range posOccurrences {
		for _, negClause := range negOccurrences {
			estimatedSize := len(posClause.Literals) + len(negClause.Literals) - 2
			if estimatedSize > bve.maxResolventSize {
				penalty += 10.0 // Heavy penalty
			}
		}
	}

	return penalty
}

// calculatePriority determines elimination priority (lower = higher priority)
func (bve *BoundedVariableElimination) calculatePriority(posCount, negCount int, cost float64) int {
	// Prefer variables with lower cost and balanced occurrences
	balance := float64(posCount + negCount)
	if posCount > negCount {
		balance *= float64(posCount) / float64(negCount)
	} else if negCount > posCount {
		balance *= float64(negCount) / float64(posCount)
	}

	return int(cost*10 + balance)
}

// sortCandidatesByCost sorts elimination candidates by cost (ascending)
func (bve *BoundedVariableElimination) sortCandidatesByCost() {
	// Simple insertion sort for small arrays
	for i := 1; i < len(bve.eliminationQueue); i++ {
		key := bve.eliminationQueue[i]
		j := i - 1

		for j >= 0 && bve.eliminationQueue[j].Cost > key.Cost {
			bve.eliminationQueue[j+1] = bve.eliminationQueue[j]
			j--
		}
		bve.eliminationQueue[j+1] = key
	}
}

// isEliminable checks if a variable can still be eliminated
func (bve *BoundedVariableElimination) isEliminable(variable string, cnf *CNF, assignment Assignment) bool {
	// Skip if already assigned
	if assignment.IsAssigned(variable) {
		return false
	}

	// Check current occurrence counts
	posCount := len(bve.positiveOccurrence[variable])
	negCount := len(bve.negativeOccurrence[variable])

	// Must have both positive and negative occurrences
	if posCount == 0 || negCount == 0 {
		return false
	}

	// Check cost threshold
	cost := bve.calculateEliminationCost(variable)
	return cost <= bve.costThreshold
}

// eliminatePureVariable removes clauses containing a pure variable
func (bve *BoundedVariableElimination) eliminatePureVariable(variable string, cnf *CNF) {
	// Remove all clauses containing this variable (in any polarity)
	clausesToRemove := mustAllocSlice[*Clause](scopeOrDefault(bve.scope).scratch, len(bve.positiveOccurrence[variable])+len(bve.negativeOccurrence[variable]))

	// Collect clauses to remove
	if posOccurrences := bve.positiveOccurrence[variable]; len(posOccurrences) > 0 {
		clausesToRemove = append(clausesToRemove, posOccurrences...)
	}
	if negOccurrences := bve.negativeOccurrence[variable]; len(negOccurrences) > 0 {
		clausesToRemove = append(clausesToRemove, negOccurrences...)
	}

	// Remove clauses from CNF
	for _, clauseToRemove := range clausesToRemove {
		bve.removeClauseFromCNF(cnf, clauseToRemove)
	}

	bve.resolvedClauses += int64(len(clausesToRemove))
}

// removeClausesContaining removes all clauses containing the specified variable
func (bve *BoundedVariableElimination) removeClausesContaining(variable string, cnf *CNF) {
	for _, clauses := range [...][]*Clause{bve.positiveOccurrence[variable], bve.negativeOccurrence[variable]} {
		for _, clause := range clauses {
			bve.removeClauseFromCNF(cnf, clause)
		}
	}
}

// removeClauseFromCNF removes a specific clause from the CNF
func (bve *BoundedVariableElimination) removeClauseFromCNF(cnf *CNF, clauseToRemove *Clause) {
	clauseToRemove.Deleted = true
}

// updateOccurrenceListsAfterElimination updates occurrence lists after elimination
func (bve *BoundedVariableElimination) updateOccurrenceListsAfterElimination(eliminatedVar string, newClauses []*Clause) {
	// Remove eliminated variable from occurrence lists
	delete(bve.positiveOccurrence, eliminatedVar)
	delete(bve.negativeOccurrence, eliminatedVar)

	// Add new resolvents to occurrence lists
	for _, clause := range newClauses {
		for _, lit := range clause.Literals {
			if lit.Negated {
				bve.negativeOccurrence[lit.Variable] = append(bve.negativeOccurrence[lit.Variable], clause)
			} else {
				bve.positiveOccurrence[lit.Variable] = append(bve.positiveOccurrence[lit.Variable], clause)
			}
		}
	}
}

// cleanupEliminatedVariables removes nil clauses and updates variable lists
func (bve *BoundedVariableElimination) cleanupEliminatedVariables(cnf *CNF, eliminated map[string]bool) {
	compactCNFClausesInPlace(cnf)
	compactCNFVariablesInPlace(cnf, eliminated)
}

// GetStatistics returns variable elimination statistics
func (bve *BoundedVariableElimination) GetStatistics() map[string]int64 {
	return map[string]int64{
		"eliminatedVars":   bve.eliminatedVars,
		"resolvedClauses":  bve.resolvedClauses,
		"addedResolvents":  bve.addedResolvents,
		"skippedVariables": bve.skippedVariables,
	}
}

// Reset clears variable elimination state
func (bve *BoundedVariableElimination) Reset() {
	bve.eliminatedVars = 0
	bve.resolvedClauses = 0
	bve.addedResolvents = 0
	bve.skippedVariables = 0

	for k := range bve.positiveOccurrence {
		delete(bve.positiveOccurrence, k)
	}
	for k := range bve.negativeOccurrence {
		delete(bve.negativeOccurrence, k)
	}
	for k := range bve.substitutions {
		delete(bve.substitutions, k)
	}
	for k := range bve.processedClauses {
		delete(bve.processedClauses, k)
	}

	bve.eliminationQueue = bve.eliminationQueue[:0]
	bve.resolutionCache = bve.resolutionCache[:0]
}

// FailedLiteralProber implements advanced failed literal probing with modern optimizations
type FailedLiteralProber struct {
	scope *AllocScope
	// Configuration
	maxProbingDepth     int     // Maximum search depth during probing
	maxCandidates       int     // Maximum number of literals to probe
	maxProbingTime      int64   // Maximum time to spend probing (nanoseconds)
	enableDoubleProbing bool    // Enable probing both polarities
	enableHyperProbing  bool    // Enable hyper binary resolution during probing
	costThreshold       float64 // Cost threshold for candidate selection

	// Statistics
	failedLiteralsFound int64
	unitsLearned        int64
	equivalencesFound   int64
	hyperbinariesFound  int64
	probingAttempts     int64
	probingTime         int64

	// Temporary solver for probing
	probingSolver Solver

	// Performance optimizations
	candidateQueue      []ProbingCandidate
	probingCache        map[string]ProbingResult
	literalImplications map[string][]Literal // Literal -> implied literals
	binaryImplications  map[string][]Literal // For hyper binary resolution

	// State management
	originalCNF       *CNF
	probingAssignment Assignment
	impliedUnits      []Literal

	// Advanced features
	equivalenceClasses  map[string]string    // Variable -> representative
	probingOrder        []ProbingCandidate   // Optimized probing order
	watchedImplications map[string][]*Clause // For efficient implication tracking
}

// ProbingCandidate represents a literal candidate for failed literal probing
type ProbingCandidate struct {
	Literal     Literal
	Priority    float64 // Lower = higher priority
	Depth       int     // Probing depth
	Implied     int     // Number of literals this implies
	BinaryCount int     // Number of binary clauses involving this literal
	Occurrences int     // Total occurrences in formula
}

// ProbingResult caches the result of probing a literal
type ProbingResult struct {
	Failed      bool      // True if literal causes immediate conflict
	Implied     []Literal // Literals implied by this assignment
	Conflict    *Clause   // Conflict clause if failed
	Equivalents []Literal // Equivalent literals found
	Cost        int       // Cost of this probing (time/operations)
	Probed      Literal   // NEW: the literal that was probed
}

// NewFailedLiteralProber creates a new failed literal prober with default settings
func NewFailedLiteralProber() *FailedLiteralProber {
	return newFailedLiteralProberWithScope(nil)
}

func newFailedLiteralProberWithScope(scope *AllocScope) *FailedLiteralProber {
	return &FailedLiteralProber{
		scope:               scopeOrDefault(scope),
		maxProbingDepth:     10,   // Reasonable depth limit
		maxCandidates:       200,  // Limit probing attempts
		maxProbingTime:      5e9,  // 5 seconds maximum
		enableDoubleProbing: true, // Probe both polarities
		enableHyperProbing:  true, // Enable hyper binary resolution
		costThreshold:       50.0, // Cost threshold for candidate selection

		probingSolver:       NewDPLLSolver(), // Use lightweight solver for probing
		probingCache:        make(map[string]ProbingResult),
		literalImplications: make(map[string][]Literal),
		binaryImplications:  make(map[string][]Literal),
		equivalenceClasses:  make(map[string]string),
		watchedImplications: make(map[string][]*Clause),
	}
}

// ProbeFailedLiterals is the main entry point for failed literal probing
func (flp *FailedLiteralProber) ProbeFailedLiterals(cnf *CNF, assignment Assignment) []Literal {
	defer runtime.KeepAlive(cnf)
	start := time.Now()
	defer func() { flp.probingTime += time.Since(start).Nanoseconds() }()
	clear(flp.probingCache)
	flp.impliedUnits = nil
	flp.buildImplicationStructures(cnf)

	// The assignment excludes already assigned variables from the candidates. Each persisted clause must
	// follow from the formula alone, independently of those assignments.
	for _, candidate := range flp.generateProbingCandidates(cnf, assignment) {
		if time.Since(start).Nanoseconds() > flp.maxProbingTime {
			break
		}
		flp.checkProbe(candidate.Literal, cnf)
	}
	return flp.impliedUnits
}

func (flp *FailedLiteralProber) checkProbe(lit Literal, cnf *CNF) {
	result := flp.checkProbePolarity(lit, cnf)
	if flp.enableDoubleProbing && !result.Failed {
		flp.checkProbePolarity(lit.Negate(), cnf)
	}
}

func (flp *FailedLiteralProber) checkProbePolarity(lit Literal, cnf *CNF) ProbingResult {
	key := flp.literalKey(lit)
	if result, cached := flp.probingCache[key]; cached {
		return result
	}
	flp.probingAttempts++
	result := flp.probeLiteral(lit, cnf, nil)
	flp.probingCache[key] = result
	if result.Failed {
		unit := cnfOwnerScope(cnf).mustClause(lit.Negate())
		cnf.AddClause(unit)
		flp.impliedUnits = append(flp.impliedUnits, unit.Literals[0])
		flp.failedLiteralsFound++
		flp.unitsLearned++
	}
	flp.processEquivalences(result)
	flp.processImplications(result, cnf)
	return result
}

// probeLiteral performs probing on a single literal
func (flp *FailedLiteralProber) probeLiteral(literal Literal, cnf *CNF, assignment Assignment) ProbingResult {
	// Check cache first
	if cached, exists := flp.probingCache[flp.literalKey(literal)]; exists {
		return cached
	}

	scratch := scopeOrDefault(flp.scope).scratch
	result := ProbingResult{
		Failed:      false,
		Implied:     mustAllocSlice[Literal](scratch, 0),
		Equivalents: mustAllocSlice[Literal](scratch, 0),
		Probed:      literal, // NEW
	}

	// Create test assignment with the probed literal
	testAssignment := assignment.Clone()
	testAssignment[literal.Variable] = !literal.Negated

	// Perform unit propagation to see what this implies
	implications, conflict := flp.performProbingWithUnitPropagation(cnf, testAssignment, literal)

	if conflict != nil {
		result.Failed = true
		result.Conflict = conflict
	} else {
		result.Implied = implications
	}

	return result
}

// performProbingWithUnitPropagation performs unit propagation during probing
func (flp *FailedLiteralProber) performProbingWithUnitPropagation(cnf *CNF, assignment Assignment, _ Literal) ([]Literal, *Clause) {
	var implications []Literal
	conflict := propagateUnits(cnf.Clauses, nil, assignment, flp.maxProbingDepth, func(lit Literal) {
		implications = append(implications, lit)
	})
	return implications, conflict
}

// processEquivalences extracts equivalence relationships from probing results
func (flp *FailedLiteralProber) processEquivalences(result ProbingResult) {
	if result.Failed || len(result.Equivalents) == 0 {
		return
	}

	// Process equivalence relationships
	for _, equiv := range result.Equivalents {
		// Update equivalence classes
		flp.updateEquivalenceClasses(equiv)
		flp.equivalencesFound++
	}
}

// processImplications extracts and processes implications from probing
func (flp *FailedLiteralProber) processImplications(result ProbingResult, cnf *CNF) {
	if result.Failed {
		return
	}

	// Process hyper binary resolutions if enabled
	if flp.enableHyperProbing {
		flp.performHyperBinaryResolution(result, cnf)
	}
}

// performHyperBinaryResolution performs hyper binary resolution during probing
func (flp *FailedLiteralProber) performHyperBinaryResolution(result ProbingResult, cnf *CNF) {
	// Need the probed literal to encode (¬probed -> v) as (probed ∨ v)
	if result.Probed.Variable == "" {
		return
	}

	probed := result.Probed
	keyProbedNeg := flp.literalKey(probed.Negate())

	// First hop: (¬probed -> u)
	firstHops, ok := flp.binaryImplications[keyProbedNeg]
	if !ok || len(firstHops) == 0 {
		return
	}

	for _, u := range firstHops {
		// Second hop: (u -> v)
		seconds, ok := flp.binaryImplications[flp.literalKey(u)]
		if !ok {
			continue
		}
		for _, v := range seconds {
			// Target clause (probed ∨ v) encodes (¬probed -> v)
			if v.Equals(probed.Negate()) {
				continue // (probed ∨ ¬probed) tautology
			}
			if flp.hasBinaryClause(cnf, probed, v) {
				continue // already present
			}
			// Create and register the new binary clause
			clause := cnfOwnerScope(cnf).mustClause(probed, v)
			cnf.AddClause(clause)
			flp.registerBinaryClause(probed, v)
			flp.hyperbinariesFound++
		}
	}
}

// hasBinaryClause checks if a binary clause (a ∨ b) already exists in the CNF
func (flp *FailedLiteralProber) hasBinaryClause(cnf *CNF, a, b Literal) bool {
	for _, c := range cnf.Clauses {
		if c == nil || len(c.Literals) != 2 {
			continue
		}
		l0, l1 := c.Literals[0], c.Literals[1]
		if (l0.Equals(a) && l1.Equals(b)) || (l0.Equals(b) && l1.Equals(a)) {
			return true
		}
	}
	return false
}

// registerBinaryClause updates the binary implication graph for (a ∨ b):
// adds (¬a -> b) and (¬b -> a)
func (flp *FailedLiteralProber) registerBinaryClause(a, b Literal) {
	keyANeg := flp.literalKey(a.Negate())
	keyBNeg := flp.literalKey(b.Negate())

	// append unique
	if !flp.containsImplication(keyANeg, b) {
		flp.binaryImplications[keyANeg] = append(flp.binaryImplications[keyANeg], b)
	}
	if !flp.containsImplication(keyBNeg, a) {
		flp.binaryImplications[keyBNeg] = append(flp.binaryImplications[keyBNeg], a)
	}
}

func (flp *FailedLiteralProber) containsImplication(key string, to Literal) bool {
	list := flp.binaryImplications[key]
	for _, x := range list {
		if x.Equals(to) {
			return true
		}
	}
	return false
}

// updateEquivalenceClasses manages equivalence class data structure
func (flp *FailedLiteralProber) updateEquivalenceClasses(literal Literal) {
	variable := literal.Variable
	if _, exists := flp.equivalenceClasses[variable]; !exists {
		flp.equivalenceClasses[variable] = variable // Self-representative initially
	}
}

// literalKey creates a string key for a literal
func (flp *FailedLiteralProber) literalKey(lit Literal) string {
	if lit.Negated {
		return "-" + lit.Variable
	}
	return "+" + lit.Variable
}

// generateProbingCandidates generates and ranks literals for probing
func (flp *FailedLiteralProber) generateProbingCandidates(cnf *CNF, assignment Assignment) []ProbingCandidate {
	flp.candidateQueue = flp.candidateQueue[:0]
	seen := make(map[Literal]bool)
	for _, clause := range cnf.Clauses {
		if clause == nil || clause.Deleted {
			continue
		}
		for _, lit := range clause.Literals {
			if assignment.IsAssigned(lit.Variable) || seen[lit] {
				continue
			}
			seen[lit] = true
			priority := flp.calculateCandidatePriority(lit, cnf)
			flp.candidateQueue = append(flp.candidateQueue, ProbingCandidate{Literal: lit, Priority: priority})
		}
	}
	flp.sortCandidatesByPriority()
	return flp.candidateQueue[:min(len(flp.candidateQueue), flp.maxCandidates)]
}

// calculateCandidatePriority calculates the priority for a probing candidate

func (flp *FailedLiteralProber) calculateCandidatePriority(lit Literal, cnf *CNF) float64 {
	priority := 0.0
	for _, clause := range cnf.Clauses {
		if clause == nil || clause.Deleted || !clause.Contains(lit) {
			continue
		}
		priority += 0.1
		if len(clause.Literals) <= 2 {
			priority += 1 / float64(len(clause.Literals))
		}
	}
	return priority
}

// sortCandidatesByPriority sorts probing candidates by priority (descending)
func (flp *FailedLiteralProber) sortCandidatesByPriority() {
	// Simple insertion sort
	for i := 1; i < len(flp.candidateQueue); i++ {
		key := flp.candidateQueue[i]
		j := i - 1

		for j >= 0 && flp.candidateQueue[j].Priority < key.Priority {
			flp.candidateQueue[j+1] = flp.candidateQueue[j]
			j--
		}
		flp.candidateQueue[j+1] = key
	}
}

// buildImplicationStructures builds efficient data structures for implication tracking
func (flp *FailedLiteralProber) buildImplicationStructures(cnf *CNF) {
	clear(flp.literalImplications)
	clear(flp.binaryImplications)
	for _, clause := range cnf.Clauses {
		if clause != nil && !clause.Deleted && len(clause.Literals) == 2 {
			flp.registerBinaryClause(clause.Literals[0], clause.Literals[1])
		}
	}
}

// buildWatchedImplications builds watched literal structures for efficient propagation
func (flp *FailedLiteralProber) buildWatchedImplications(cnf *CNF) {
	// Clear previous structures
	for k := range flp.watchedImplications {
		delete(flp.watchedImplications, k)
	}

	// Build watched literal lists for each clause
	for _, clause := range cnf.Clauses {
		if len(clause.Literals) < 2 {
			continue
		}

		// Watch the first two literals
		lit1 := clause.Literals[0]
		lit2 := clause.Literals[1]

		key1 := flp.literalKey(lit1)
		key2 := flp.literalKey(lit2)

		flp.watchedImplications[key1] = append(flp.watchedImplications[key1], clause)
		flp.watchedImplications[key2] = append(flp.watchedImplications[key2], clause)
	}
}

// GetStatistics returns failed literal probing statistics
func (flp *FailedLiteralProber) GetStatistics() map[string]int64 {
	return map[string]int64{
		"failedLiteralsFound": flp.failedLiteralsFound,
		"unitsLearned":        flp.unitsLearned,
		"equivalencesFound":   flp.equivalencesFound,
		"hyperbinariesFound":  flp.hyperbinariesFound,
		"probingAttempts":     flp.probingAttempts,
		"probingTimeNs":       flp.probingTime,
	}
}

// Reset clears failed literal prober state
func (flp *FailedLiteralProber) Reset() {
	flp.failedLiteralsFound = 0
	flp.unitsLearned = 0
	flp.equivalencesFound = 0
	flp.hyperbinariesFound = 0
	flp.probingAttempts = 0
	flp.probingTime = 0

	for k := range flp.probingCache {
		delete(flp.probingCache, k)
	}
	for k := range flp.literalImplications {
		delete(flp.literalImplications, k)
	}
	for k := range flp.binaryImplications {
		delete(flp.binaryImplications, k)
	}
	for k := range flp.equivalenceClasses {
		delete(flp.equivalenceClasses, k)
	}
	for k := range flp.watchedImplications {
		delete(flp.watchedImplications, k)
	}

	flp.candidateQueue = flp.candidateQueue[:0]
	flp.impliedUnits = flp.impliedUnits[:0]
	flp.probingOrder = flp.probingOrder[:0]

	if flp.probingSolver != nil {
		flp.probingSolver.Reset()
	}
}

func skipPropagationClause(clause, excluded *Clause) bool {
	return clause == nil || clause == excluded || clause.Deleted
}
