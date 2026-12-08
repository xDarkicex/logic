package sat

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/xDarkicex/memory"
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

func TestMaxSATDetailedStatusAndEdgeCases(t *testing.T) {
	t.Run("zero_weights_mixed_and_forced_drop", checkMaxSATZeroWeight)

	t.Run("weighted_ties_optimal_value", checkMaxSATTies)

	t.Run("empty_hard_clause_is_unsat", checkMaxSATEmptyHard)

	t.Run("no_soft_clauses_sat_and_unsat", checkMaxSATHardOnly)

	t.Run("invalid_weights_return_error", checkMaxSATInvalidWeights)

	t.Run("total_weight_overflow_returns_error", checkMaxSATWeightOverflow)

	t.Run("tautological_hard_and_soft_clauses", checkMaxSATTautologies)
}

func checkMaxSATZeroWeight(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	m.AddHardClause(nlit("a")) // forces soft clause a to be violated
	m.AddSoftClause(0, plit("a"))
	m.AddSoftClause(0, plit("b"))
	m.AddSoftClause(5, plit("c"))
	res := m.SolveDetailed(3 * time.Second)
	if res.Status != MaxSATOptimal || !res.Complete || !res.Optimal || !res.Found || res.Error != nil {
		t.Fatalf("unexpected status: %+v", res)
	}
	if res.DroppedWeight != 0 {
		t.Fatalf("expected 0 dropped weight, got %v", res.DroppedWeight)
	}
	if res.Assignment["a"] || !res.Assignment["c"] {
		t.Fatalf("unexpected assignment: %v", res.Assignment)
	}
}

func checkMaxSATTies(t *testing.T) {
	cnf := NewCNF()
	NewCardinalityEncoder(cnf).AtMostK(cardLits("a", "b", "c"), 1)
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	m.AddHardCNF(cnf)
	m.AddSoftClause(4, plit("a"))
	m.AddSoftClause(4, plit("b"))
	m.AddSoftClause(4, plit("c"))
	res := m.SolveDetailed(3 * time.Second)
	if res.Status != MaxSATOptimal || !res.Complete || !res.Optimal {
		t.Fatalf("unexpected status: %+v", res)
	}
	if res.DroppedWeight != 8 {
		t.Fatalf("expected dropped weight 8, got %v", res.DroppedWeight)
	}
	picked := 0
	for _, k := range []string{"a", "b", "c"} {
		if res.Assignment[k] {
			picked++
		}
	}
	if picked != 1 {
		t.Fatalf("expected exactly 1 selected, got %v", res.Assignment)
	}
}

func checkMaxSATEmptyHard(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	m.AddHardClause()
	m.AddSoftClause(2, plit("a"))
	res := m.SolveDetailed(3 * time.Second)
	if res.Status != MaxSATUnsat || !res.Complete || res.Optimal || res.Found || res.Error != nil {
		t.Fatalf("expected proven UNSAT, got %+v", res)
	}
}

func checkMaxSATHardOnly(t *testing.T) {
	mSat := NewWeightedPartialMaxSAT()
	defer func() { _ = mSat.Close() }()
	mSat.AddHardClause(plit("x"))
	res := mSat.SolveDetailed(3 * time.Second)
	if res.Status != MaxSATOptimal || !res.Optimal || res.DroppedWeight != 0 || !res.Assignment["x"] {
		t.Fatalf("expected optimal SAT with 0 softs, got %+v", res)
	}

	mUnsat := NewWeightedPartialMaxSAT()
	defer func() { _ = mUnsat.Close() }()
	mUnsat.AddHardClause(plit("x"))
	mUnsat.AddHardClause(nlit("x"))
	resU := mUnsat.SolveDetailed(3 * time.Second)
	if !provedMaxSATUnsat(resU) {
		t.Fatalf("expected proven UNSAT with 0 softs, got %+v", resU)
	}
}

func checkMaxSATInvalidWeights(t *testing.T) {
	for _, w := range []float64{-1, math.NaN(), math.Inf(1)} {
		m := NewWeightedPartialMaxSAT()
		m.AddSoftClause(w, plit("a"))
		res := m.SolveDetailed(time.Second)
		_ = m.Close()
		if res.Status != MaxSATError || res.Error == nil || res.Complete || res.Optimal {
			t.Fatalf("weight %v should return MaxSATError, got %+v", w, res)
		}
	}
}

func checkMaxSATWeightOverflow(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	m.AddHardClause(nlit("a"))
	m.AddSoftClause(math.MaxFloat64, plit("a"))
	m.AddSoftClause(math.MaxFloat64, plit("a"))
	res := m.SolveDetailed(time.Second)
	if res.Status != MaxSATError || res.Error == nil || res.Complete || res.Optimal {
		t.Fatalf("expected MaxSATError on weight overflow, got %+v", res)
	}
}

func checkMaxSATTautologies(t *testing.T) {
	for _, useHard := range []bool{false, true} {
		t.Run(fmt.Sprintf("hard=%v", useHard), func(t *testing.T) {
			m := NewWeightedPartialMaxSAT()
			defer func() { _ = m.Close() }()
			m.AddHardClause(nlit("a"))
			m.AddHardClause(nlit("b"))
			lits := []Literal{plit("a"), plit("a"), nlit("a"), plit("b")}
			if useHard {
				m.AddHardClause(lits...)
			} else {
				m.AddSoftClause(5, lits...)
			}
			res := m.SolveDetailed(time.Second)
			if !res.Optimal || res.DroppedWeight != 0 || res.Assignment["a"] || res.Assignment["b"] {
				t.Fatalf("tautological clause failed: %+v", res)
			}
		})
	}
}

type clauseDef struct {
	lits []Literal
}

type softDef struct {
	weight float64
	lits   []Literal
}

type maxSATOracleCase struct {
	name  string
	vars  []string
	hard  []clauseDef
	softs []softDef
}

func TestMaxSATExhaustiveAgainstIndependentOracle(t *testing.T) {
	cases := []maxSATOracleCase{
		{
			name: "4var_multi_lit_and_ties",
			vars: []string{"x0", "x1", "x2", "x3"},
			hard: []clauseDef{
				{lits: []Literal{nlit("x0"), nlit("x1")}},
				{lits: []Literal{nlit("x2"), plit("x3")}},
			},
			softs: []softDef{
				{weight: 5, lits: []Literal{plit("x0")}},
				{weight: 5, lits: []Literal{plit("x1")}},
				{weight: 3, lits: []Literal{plit("x2")}},
				{weight: 2, lits: []Literal{nlit("x3")}},
				{weight: 4, lits: []Literal{plit("x0"), plit("x2")}},
			},
		},
		{
			name: "5var_zero_weights_and_disjunctions",
			vars: []string{"v0", "v1", "v2", "v3", "v4"},
			hard: []clauseDef{
				{lits: []Literal{plit("v0"), plit("v1")}},
				{lits: []Literal{nlit("v0"), nlit("v2")}},
				{lits: []Literal{nlit("v1"), nlit("v3")}},
				{lits: []Literal{nlit("v2"), nlit("v4")}},
			},
			softs: []softDef{
				{weight: 0, lits: []Literal{plit("v0")}},
				{weight: 7, lits: []Literal{plit("v2"), plit("v3")}},
				{weight: 6, lits: []Literal{plit("v4")}},
				{weight: 3, lits: []Literal{nlit("v1"), plit("v2")}},
				{weight: 0, lits: []Literal{nlit("v4")}},
				{weight: 4, lits: []Literal{plit("v1")}},
			},
		},
		{
			name: "6var_cardinality_like_constraints",
			vars: []string{"a", "b", "c", "d", "e", "f"},
			hard: []clauseDef{
				{lits: []Literal{nlit("a"), nlit("b")}},
				{lits: []Literal{nlit("b"), nlit("c")}},
				{lits: []Literal{nlit("c"), nlit("d")}},
				{lits: []Literal{nlit("d"), nlit("e")}},
				{lits: []Literal{nlit("e"), nlit("f")}},
				{lits: []Literal{plit("a"), plit("c"), plit("e")}},
			},
			softs: []softDef{
				{weight: 8, lits: []Literal{plit("a")}},
				{weight: 9, lits: []Literal{plit("b")}},
				{weight: 7, lits: []Literal{plit("c")}},
				{weight: 6, lits: []Literal{plit("d")}},
				{weight: 10, lits: []Literal{plit("e")}},
				{weight: 5, lits: []Literal{plit("f")}},
				{weight: 3, lits: []Literal{plit("b"), plit("f")}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkMaxSATOracle(t, tc)
		})
	}
}

func checkMaxSATOracle(t *testing.T, tc maxSATOracleCase) {
	t.Helper()
	best := exhaustiveMaxSATCost(tc)
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	for _, clause := range tc.hard {
		m.AddHardClause(clause.lits...)
	}
	for _, soft := range tc.softs {
		m.AddSoftClause(soft.weight, soft.lits...)
	}
	result := m.SolveDetailed(5 * time.Second)
	if math.IsInf(best, 1) {
		if !provedMaxSATUnsat(result) {
			t.Fatalf("expected UNSAT: %+v", result)
		}
		return
	}
	checkMaxSATOptimalModel(t, tc, result, best)
}

func checkMaxSATOptimalModel(t *testing.T, tc maxSATOracleCase, result *MaxSATSearchResult, best float64) {
	t.Helper()
	if result.Status != MaxSATOptimal || !result.Complete || !result.Optimal || !result.Found {
		t.Fatalf("expected optimal: %+v", result)
	}
	actual := oracleMaxSATCost(tc, result.Assignment)
	if result.DroppedWeight != best || actual != best {
		t.Fatalf("reported=%v model=%v oracle=%v assignment=%v", result.DroppedWeight, actual, best, result.Assignment)
	}
}

func exhaustiveMaxSATCost(tc maxSATOracleCase) float64 {
	best := math.Inf(1)
	for mask := range 1 << len(tc.vars) {
		a := make(Assignment, len(tc.vars))
		for i, name := range tc.vars {
			a[name] = mask&(1<<i) != 0
		}
		best = min(best, oracleMaxSATCost(tc, a))
	}
	return best
}

func oracleMaxSATCost(tc maxSATOracleCase, a Assignment) float64 {
	for _, hard := range tc.hard {
		if !oracleClauseValue(hard.lits, a) {
			return math.Inf(1)
		}
	}
	cost := 0.0
	for _, soft := range tc.softs {
		if !oracleClauseValue(soft.lits, a) {
			cost += soft.weight
		}
	}
	return cost
}

func TestMaxSATTimeoutNodeLimitAllocFailureAndCleanupPaths(t *testing.T) {
	t.Run("immediate_timeout_not_unsat", checkMaxSATImmediateTimeout)

	t.Run("tiny_timeout_mid_search_not_unsat_or_optimal", checkMaxSATSearchTimeout)

	t.Run("node_limit_truncated_not_unsat_or_optimal", checkMaxSATNodeLimit)

	t.Run("allocation_failure_propagates_as_error_not_unsat", checkMaxSATAllocationLimits)

	t.Run("solve_after_close_returns_error", checkMaxSATClosed)
}

func checkMaxSATImmediateTimeout(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	m.AddSoftClause(1, plit("a"))
	res := m.SolveDetailed(0)
	if res.Status != MaxSATTimeout || res.Complete || res.Optimal || res.Found {
		t.Fatalf("expected MaxSATTimeout, got %+v", res)
	}
	if !errors.Is(res.Error, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", res.Error)
	}
	if res.Status == MaxSATUnsat {
		t.Fatal("timeout must never be reported as UNSAT")
	}
}

func checkMaxSATSearchTimeout(t *testing.T) {
	m := buildCardinalityMaxSAT(14, 4)
	defer func() { _ = m.Close() }()
	res := m.SolveDetailed(1 * time.Nanosecond)
	if res.Status != MaxSATTimeout || res.Complete || res.Optimal {
		t.Fatalf("expected incomplete MaxSATTimeout, got %+v", res)
	}
	if !errors.Is(res.Error, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", res.Error)
	}
}

func checkMaxSATNodeLimit(t *testing.T) {
	m := buildCardinalityMaxSAT(8, 2)
	defer func() { _ = m.Close() }()
	m.MaxNodes = 3
	res := m.SolveDetailed(5 * time.Second)
	if res.Status != MaxSATNodeLimit || res.Complete || res.Optimal {
		t.Fatalf("expected MaxSATNodeLimit, got %+v", res)
	}
	if !errors.Is(res.Error, ErrMaxNodes) {
		t.Fatalf("expected ErrMaxNodes, got %v", res.Error)
	}
	if res.NodesExplored != 3 {
		t.Fatalf("expected 3 nodes explored, got %d", res.NodesExplored)
	}
}

func checkMaxSATAllocationLimits(t *testing.T) {
	slotSize := alignUp(uint64(unsafe.Sizeof(Clause{})), defaultAlign)
	cases := []struct {
		name string
		cfg  ScopeConfig
		want error
	}{
		{
			name: "clause_exhausted",
			cfg: ScopeConfig{
				ClausePoolSize:    slotSize * 2,
				ClauseSlabSize:    slotSize * 2,
				ClauseShards:      1,
				ClauseMaxSegments: 1,
			},
			want: memory.ErrFreelistExhausted,
		},
		{
			name: "literal_exhausted",
			cfg: ScopeConfig{
				LitSegmentSize: 128,
				LitMaxSegments: 1,
			},
			want: memory.ErrPoolExhausted,
		},
		{
			name: "scratch_exhausted",
			cfg: ScopeConfig{
				ScratchSegmentSize: 128,
				ScratchMaxSegments: 1,
			},
			want: memory.ErrPoolExhausted,
		},
		{
			name: "watch_exhausted",
			cfg: ScopeConfig{
				WatchSegmentSize: 128,
				WatchMaxSegments: 1,
			},
			want: memory.ErrPoolExhausted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := buildCardinalityMaxSAT(6, 2)
			defer func() { _ = m.Close() }()
			m.NodeScopeConfig = tc.cfg
			res := m.SolveDetailed(3 * time.Second)
			if res.Status != MaxSATError || res.Complete || res.Optimal {
				t.Fatalf("expected MaxSATError, got %+v", res)
			}
			if !errors.Is(res.Error, tc.want) {
				t.Fatalf("expected error %v, got %v", tc.want, res.Error)
			}
		})
	}
}

func checkMaxSATClosed(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	m.AddSoftClause(1, plit("a"))
	if err := m.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("idempotent second close failed: %v", err)
	}
	if st := m.SearchScopeStats(); st.Clauses.ReservedBytes != 0 || st.Literals.ReservedBytes != 0 || st.Scratch.ReservedBytes != 0 {
		t.Fatalf("expected zero search scope reservations after close: %+v", st)
	}
	res := m.SolveDetailed(time.Second)
	if !isClosedMaxSATResult(res) {
		t.Fatalf("expected ErrPoolFreed after close, got %+v", res)
	}
}

func TestMaxSATNodeMemoryReclaimedAcrossSequentialNodesAndRepeatedSolves(t *testing.T) {
	// Small node segments force warm reuse and verify no unbounded growth across hundreds of nodes.
	m := buildCardinalityMaxSAT(11, 3)
	defer func() { _ = m.Close() }()

	first := m.SolveDetailed(10 * time.Second)
	if !first.Complete || !hasMaxSATCost(first, 36) {
		t.Fatalf("first solve failed: %+v", first)
	}
	if first.NodesExplored < 50 {
		t.Fatalf("expected substantial B&B tree (>=50 nodes), got %d", first.NodesExplored)
	}

	checkMaxSATReclaimedScopes(t, first)
	ps := first.PeakNodeScope

	// Repeat solves sequentially; peak node usage must stay flat, not scale with solve count.
	for i := 0; i < 5; i++ {
		next := m.SolveDetailed(10 * time.Second)
		if next.Status != MaxSATOptimal || next.DroppedWeight != first.DroppedWeight {
			t.Fatalf("repeat solve #%d mismatch: %+v vs %+v", i, next, first)
		}
		if next.PeakNodeScope.Scratch.PeakReservedBytes != ps.Scratch.PeakReservedBytes {
			t.Fatalf("repeat solve #%d scratch peak grew: %d vs %d",
				i, next.PeakNodeScope.Scratch.PeakReservedBytes, ps.Scratch.PeakReservedBytes)
		}
		if next.PeakNodeScope.Clauses.LiveSlots != 0 {
			t.Fatalf("repeat solve #%d leaked clause slots: %d", i, next.PeakNodeScope.Clauses.LiveSlots)
		}
	}
}

func TestMaxSATDynamicStringsRootedAcrossGC(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()

	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("dyn_cand_%d_root_check", i)
		m.AddSoftClause(float64(i+1), plit(name))
		if i > 0 {
			prev := fmt.Sprintf("dyn_cand_%d_root_check", i-1)
			m.AddHardClause(nlit(prev), nlit(name))
		}
	}
	for round := 0; round < 4; round++ {
		runtime.GC()
	}
	res := m.SolveDetailed(5 * time.Second)
	if res.Status != MaxSATOptimal || !res.Optimal {
		t.Fatalf("expected optimal after GC, got %+v", res)
	}
	// Optimal independent set of weights [1,2,3,4,5,6] on path 0-1-2-3-4-5 is {1,3,5} (weight 2+4+6=12, dropped 1+3+5=9).
	if res.DroppedWeight != 9 {
		t.Fatalf("expected dropped weight 9, got %v (assign=%v)", res.DroppedWeight, res.Assignment)
	}
}

func TestMaxSATConcurrentIndependentInstancesAndGlobalResetIsolation(t *testing.T) {
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	stopReset := make(chan struct{})
	resetDone := make(chan struct{})
	go func() {
		defer close(resetDone)
		for {
			select {
			case <-stopReset:
				return
			default:
				ResetPool()
				runtime.Gosched()
			}
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 4; iter++ {
				m := buildCardinalityMaxSAT(7, 2)
				res := m.SolveDetailed(5 * time.Second)
				closeErr := m.Close()
				if closeErr != nil {
					errs <- fmt.Errorf("worker %d close: %w", id, closeErr)
					return
				}
				// Weights are 1..7, AtMostK=2 => best keeps 7+6=13, total=28, dropped=15.
				if !hasMaxSATCost(res, 15) {
					errs <- fmt.Errorf("worker %d iter %d wrong result: %+v", id, iter, res)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(stopReset)
	<-resetDone
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func buildCardinalityMaxSAT(n, maxKeep int) *WeightedPartialMaxSAT {
	sc := NewAllocScope(DefaultScopeConfig())
	defer func() { _ = sc.Close() }()
	cnf, err := sc.NewCNF()
	if err != nil {
		panic(err)
	}
	lits := make([]Literal, n)
	for i := 0; i < n; i++ {
		lits[i] = plit(fmt.Sprintf("c_%d", i))
	}
	NewCardinalityEncoder(cnf).AtMostK(lits, maxKeep)
	m := NewWeightedPartialMaxSAT()
	m.AddHardCNF(cnf)
	for i := 0; i < n; i++ {
		m.AddSoftClause(float64(i+1), lits[i])
	}
	return m
}

func oracleClauseValue(lits []Literal, assignment map[string]bool) bool {
	for _, lit := range lits {
		if assignment[lit.Variable] != lit.Negated {
			return true
		}
	}
	return false
}

func TestMaxSATExactBoundDistinguishesRoundedTies(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	defer func() { _ = m.Close() }()
	const baseline = 1 << 54
	m.AddHardClause(nlit("forced"))
	m.AddSoftClause(baseline, plit("forced"))
	m.AddSoftClause(1.5, plit("x"))
	m.AddSoftClause(1, nlit("x"))
	m.AddSoftClause(1, nlit("x"))
	res := m.SolveDetailed(time.Second)
	if !res.Optimal || res.DroppedWeight != baseline || res.Assignment["x"] {
		t.Fatalf("expected x=false at exact cost %d+1.5: %+v", baseline, res)
	}
}

func TestMaxSATUnpricedVariablesSurviveNodeAndSearchClose(t *testing.T) {
	m := NewWeightedPartialMaxSAT()
	cnf := &CNF{Variables: []string{"declared"}}
	m.AddHardCNF(cnf)
	m.AddHardClause(plit("hard_tautology"), nlit("hard_tautology"))
	for i := range 2 {
		name := fmt.Sprintf("soft_tautology_%d", i)
		m.AddSoftClause(math.MaxFloat64, plit(name), nlit(name))
	}
	m.AddSoftClause(0, plit("zero_weight"))
	m.MaxNodes = 1
	res := m.SolveDetailed(time.Second)
	_ = m.Close()
	runtime.GC()
	if !res.Optimal || res.DroppedWeight != 0 || res.NodesExplored != 1 {
		t.Fatalf("tautologies and zero weights should require no branching: %+v", res)
	}
	for _, name := range []string{"declared", "hard_tautology", "soft_tautology_0", "soft_tautology_1", "zero_weight"} {
		if !res.Assignment.IsAssigned(name) {
			t.Errorf("result lost variable %q: %v", name, res.Assignment)
		}
	}
}

func provedMaxSATUnsat(res *MaxSATSearchResult) bool {
	return res.Status == MaxSATUnsat && res.Complete && !res.Found && !res.Optimal
}

func checkMaxSATReclaimedScopes(t *testing.T, first *MaxSATSearchResult) {
	t.Helper()
	// After the final node reset, at most 1 warm segment per pool and 0 live clause slots.
	ps := first.PeakNodeScope
	if ps.Clauses.LiveSlots != 0 {
		t.Fatalf("expected 0 live clause slots after node resets, got %d", ps.Clauses.LiveSlots)
	}
	if ps.Clauses.LiveSegments > 1 || ps.Literals.LiveSegments > 1 || ps.Scratch.LiveSegments > 1 || ps.Watch.LiveSegments > 1 {
		t.Fatalf("overflow segments were not reclaimed on node reset: %+v", ps)
	}
	if ps.Clauses.TotalSegmentsCreated > 2 || ps.Scratch.TotalSegmentsCreated > 2 {
		t.Fatalf("segments grew instead of reusing across %d nodes: %+v", first.NodesExplored, ps)
	}
}

func hasMaxSATCost(result *MaxSATSearchResult, weight float64) bool {
	return result.Status == MaxSATOptimal && result.Optimal && result.DroppedWeight == weight
}

func isClosedMaxSATResult(res *MaxSATSearchResult) bool {
	return res.Status == MaxSATError && errors.Is(res.Error, memory.ErrPoolFreed) && !res.Complete && !res.Optimal
}
