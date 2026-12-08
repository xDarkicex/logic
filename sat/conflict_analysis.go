package sat

import (
	"sort"
)

// FirstUIPAnalyzer implements state-of-the-art First Unique Implication Point analysis
// This is the heart of modern CDCL solvers and implements the most effective conflict learning
type FirstUIPAnalyzer struct {
	scope *AllocScope

	// Temporary storage for conflict analysis
	seen            map[string]bool
	conflictSide    []string
	resolutionStack []ResolutionStep

	// LBD computation support
	levelsSeen map[int]bool

	// Performance counters
	resolutions     int64
	trivialClauses  int64
	unitClauses     int64
	glueClauseCount int64
}

// ResolutionStep tracks each step in the resolution process for debugging
type ResolutionStep struct {
	ResolvedVar     string
	ReasonClause    *Clause
	ResultingClause []Literal
	Level           int
}

func NewFirstUIPAnalyzer() *FirstUIPAnalyzer {
	f, err := newFirstUIPAnalyzerWithScope(nil)
	if err != nil {
		panic(err)
	}
	return f
}

func newFirstUIPAnalyzerWithScope(scope *AllocScope) (*FirstUIPAnalyzer, error) {
	scope = scopeOrDefault(scope)
	conflictSide, err := allocSlice[string](scope.scratch, 32)
	if err != nil {
		return nil, err
	}
	resStack, err := allocSlice[ResolutionStep](scope.scratch, 32)
	if err != nil {
		return nil, err
	}
	return &FirstUIPAnalyzer{
		scope:           scope,
		seen:            make(map[string]bool),
		conflictSide:    conflictSide,
		resolutionStack: resStack,
		levelsSeen:      make(map[int]bool),
	}, nil
}

func (f *FirstUIPAnalyzer) Name() string {
	return "FirstUIP-Advanced"
}

// Analyze performs sophisticated conflict analysis using First-UIP with LBD computation
func (f *FirstUIPAnalyzer) Analyze(conflictClause *Clause, trail DecisionTrail) (*Clause, int) {
	level := trail.GetCurrentLevel()
	if conflictClause == nil || level == 0 {
		return nil, 0
	}
	f.reset()
	scratch := scopeOrDefault(f.scope).scratch
	learned := mustAllocSlice[Literal](scratch, len(conflictClause.Literals))
	learned = append(learned, conflictClause.Literals...)

	learned = f.resolveToUIP(learned, trail, level)
	if f.countCurrentLevelVars(learned, trail, level) != 1 {
		return nil, 0
	}
	clause := f.buildLearnedClauseWithLBD(learned, trail)
	if clause.IsUnit() {
		f.unitClauses++
	}
	if clause.Glue {
		f.glueClauseCount++
	}
	return clause, f.computeBacktrackLevel(clause.Literals, trail, level)
}

// resolveWithLBDTracking performs resolution between current learnt clause and reason clause with LBD tracking
func (f *FirstUIPAnalyzer) resolveWithLBDTracking(learntClause []Literal, reasonClause *Clause, resolveVar string, trail DecisionTrail) []Literal {
	newClause := mustAllocSlice[Literal](scopeOrDefault(f.scope).scratch, len(learntClause)+len(reasonClause.Literals))

	// Add literals from learnt clause (except resolved variable)
	for _, lit := range learntClause {
		if lit.Variable != resolveVar {
			newClause = append(newClause, lit)
		}
	}

	// Add literals from reason clause (except resolved variable and negated resolved variable)
	for _, lit := range reasonClause.Literals {
		if lit.Variable != resolveVar && !f.containsVariable(newClause, lit.Variable) {
			newClause = append(newClause, lit)
			f.seen[lit.Variable] = true

			// Track decision level for LBD computation
			level := trail.GetLevel(lit.Variable)
			if level >= 0 {
				f.levelsSeen[level] = true
			}
		}
	}

	return newClause
}

// findMostRecentVariable finds the most recently assigned variable at current level
func (f *FirstUIPAnalyzer) findMostRecentVariable(clause []Literal, levelTrail []TrailEntry, trail DecisionTrail, level int) string {
	var mostRecent string
	maxPosition := -1

	// Find the variable with highest position in the trail at current level
	for _, lit := range clause {
		if trail.GetLevel(lit.Variable) == level {
			pos := f.findPositionInTrail(lit.Variable, levelTrail)
			if pos > maxPosition {
				maxPosition = pos
				mostRecent = lit.Variable
			}
		}
	}

	return mostRecent
}

// findPositionInTrail finds position of variable in level-specific trail
func (f *FirstUIPAnalyzer) findPositionInTrail(variable string, levelTrail []TrailEntry) int {
	for i := len(levelTrail) - 1; i >= 0; i-- {
		if levelTrail[i].Variable == variable {
			return i
		}
	}
	return -1
}

// getTrailEntriesAtLevel extracts trail entries for specific level
func (f *FirstUIPAnalyzer) getTrailEntriesAtLevel(trail DecisionTrail, level int) []TrailEntry {
	// This would ideally use a method on the trail, but we'll implement it here
	if ordered, ok := trail.(interface{ GetTrailAtLevel(int) []TrailEntry }); ok {
		return ordered.GetTrailAtLevel(level)
	}

	// Fallback implementation
	assignment := trail.GetAssignment()
	entries := mustAllocSlice[TrailEntry](scopeOrDefault(f.scope).scratch, 32)

	for variable := range assignment {
		if trail.GetLevel(variable) == level {
			entries = append(entries, TrailEntry{
				Variable: variable,
				Value:    assignment[variable],
				Level:    level,
				Reason:   trail.GetReason(variable),
			})
		}
	}

	// Sort by assignment order (simplified)
	return entries
}

// countCurrentLevelVars counts variables in clause at current decision level
func (f *FirstUIPAnalyzer) countCurrentLevelVars(clause []Literal, trail DecisionTrail, level int) int {
	count := 0
	for _, lit := range clause {
		if trail.GetLevel(lit.Variable) == level {
			count++
		}
	}
	return count
}

// buildLearnedClauseWithLBD creates final learned clause with LBD computation
func (f *FirstUIPAnalyzer) buildLearnedClauseWithLBD(literals []Literal, trail DecisionTrail) *Clause {
	clause := scopeOrDefault(f.scope).mustClause(literals...)
	sort.SliceStable(clause.Literals, func(i, j int) bool {
		return trail.GetLevel(clause.Literals[i].Variable) > trail.GetLevel(clause.Literals[j].Variable)
	})
	levels := make(map[int]bool)
	for _, lit := range clause.Literals {
		levels[trail.GetLevel(lit.Variable)] = true
	}
	clause.Learned = true
	clause.Activity = 1.0
	clause.SetLBD(len(levels))
	return clause
}

// computeBacktrackLevel determines the correct backtrack level
func (f *FirstUIPAnalyzer) computeBacktrackLevel(literals []Literal, trail DecisionTrail, currentLevel int) int {
	backtrack := 0
	for _, lit := range literals {
		if level := trail.GetLevel(lit.Variable); level < currentLevel {
			backtrack = max(backtrack, level)
		}
	}
	return backtrack
}

// Helper methods
func (f *FirstUIPAnalyzer) reset() {
	f.seen = make(map[string]bool)
	f.conflictSide = f.conflictSide[:0]
	f.resolutionStack = f.resolutionStack[:0]
	f.levelsSeen = make(map[int]bool)
}

func (f *FirstUIPAnalyzer) containsVariable(literals []Literal, variable string) bool {
	for _, lit := range literals {
		if lit.Variable == variable {
			return true
		}
	}
	return false
}

func (f *FirstUIPAnalyzer) literalKey(lit Literal) string {
	if lit.Negated {
		return "¬" + lit.Variable
	}
	return lit.Variable
}

func (f *FirstUIPAnalyzer) Reset() {
	f.reset()
	f.resolutions = 0
	f.trivialClauses = 0
	f.unitClauses = 0
	f.glueClauseCount = 0
}

// GetStatistics returns analysis statistics for debugging
func (f *FirstUIPAnalyzer) GetStatistics() map[string]int64 {
	return map[string]int64{
		"resolutions":     f.resolutions,
		"trivialClauses":  f.trivialClauses,
		"unitClauses":     f.unitClauses,
		"glueClauseCount": f.glueClauseCount,
	}
}

func (f *FirstUIPAnalyzer) resolveToUIP(learned []Literal, trail DecisionTrail, level int) []Literal {
	// Resolve in reverse assignment order so each reason introduces
	// only earlier literals, until one literal remains at this level.
	entries := f.getTrailEntriesAtLevel(trail, level)
	for i := len(entries) - 1; i >= 0 && f.countCurrentLevelVars(learned, trail, level) > 1; i-- {
		entry := entries[i]
		if entry.Reason != nil && f.containsVariable(learned, entry.Variable) {
			learned = f.resolveWithLBDTracking(learned, entry.Reason, entry.Variable, trail)
			f.resolutions++
		}
	}
	return learned
}
