package sat

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/xDarkicex/memory"
)

func TestSegmentedClausePoolGrowthOwnershipReuseAndCleanup(t *testing.T) {
	slotSize := alignUp(uint64(unsafe.Sizeof(Clause{})), defaultAlign)
	// 4 slots per segment forces multiple segment creations with only 20 clauses.
	segBytes := slotSize * 4
	pool := newSegmentedClausePool(segBytes, segBytes, 1, 0)
	defer func() { _ = pool.close() }()

	const totalClauses = 20
	allocated := make([]*Clause, 0, totalClauses)
	for i := 0; i < totalClauses; i++ {
		c, err := pool.allocate()
		if err != nil {
			t.Fatalf("allocate #%d failed: %v", i, err)
		}
		c.ID = i + 1
		allocated = append(allocated, c)
	}

	st := pool.stats()
	if st.LiveSegments < 4 {
		t.Fatalf("expected at least 4 clause segments, got %+v", st)
	}
	if st.LiveSlots != totalClauses {
		t.Fatalf("expected %d live slots, got %d", totalClauses, st.LiveSlots)
	}
	createdBeforeFree := st.TotalSegmentsCreated

	releaseTestClauseSlots(t, pool, allocated)

	reuseTestClauseSlots(t, pool, totalClauses, createdBeforeFree)
	checkTestClausePoolResetAndClose(t, pool, createdBeforeFree)

}

func TestSegmentedArenaPoolGrowthResetOversizedAndClose(t *testing.T) {
	pool := newSegmentedArenaPool(256, 0)
	defer func() { _ = pool.close() }()

	// Force multiple segments (each 128B takes half a 256B segment).
	for i := 0; i < 8; i++ {
		buf, err := pool.Allocate(128)
		if err != nil {
			t.Fatalf("allocate #%d failed: %v", i, err)
		}
		if len(buf) != 128 {
			t.Fatalf("unexpected len %d", len(buf))
		}
	}
	st := pool.stats()
	if st.LiveSegments < 4 || st.TotalSegmentsCreated < 4 {
		t.Fatalf("expected >=4 arena segments, got %+v", st)
	}

	checkTestArenaPoolReset(t, pool)
	checkOversizedArenaPool(t)
	checkTestArenaPoolClosed(t, pool)
}

func TestAllocScopeSegmentCapsPropagateErrors(t *testing.T) {
	slotSize := alignUp(uint64(unsafe.Sizeof(Clause{})), defaultAlign)

	t.Run("clause_cap", func(t *testing.T) {
		sc := NewAllocScope(ScopeConfig{
			ClausePoolSize:    slotSize * 2,
			ClauseSlabSize:    slotSize * 2,
			ClauseShards:      1,
			ClauseMaxSegments: 1,
		})
		defer func() { _ = sc.Close() }()
		var sawErr error
		for i := 0; i < 64; i++ {
			if _, err := sc.NewClause(plit(fmt.Sprintf("v_%d", i))); err != nil {
				sawErr = err
				break
			}
		}
		if !errors.Is(sawErr, memory.ErrFreelistExhausted) {
			t.Fatalf("expected ErrFreelistExhausted, got %v", sawErr)
		}
	})

	t.Run("literal_cap", func(t *testing.T) {
		sc := NewAllocScope(ScopeConfig{
			LitSegmentSize: 128,
			LitMaxSegments: 1,
		})
		defer func() { _ = sc.Close() }()
		var sawErr error
		for i := 0; i < 64; i++ {
			if _, err := sc.NewClause(plit(fmt.Sprintf("a_%d", i)), plit(fmt.Sprintf("b_%d", i))); err != nil {
				sawErr = err
				break
			}
		}
		if !errors.Is(sawErr, memory.ErrPoolExhausted) {
			t.Fatalf("expected ErrPoolExhausted, got %v", sawErr)
		}
	})

	t.Run("scratch_cap", func(t *testing.T) {
		sc := NewAllocScope(ScopeConfig{
			ScratchSegmentSize: 128,
			ScratchMaxSegments: 1,
		})
		defer func() { _ = sc.Close() }()
		if _, err := sc.NewCNFWithCapacity(64, 64); !errors.Is(err, memory.ErrPoolExhausted) {
			t.Fatalf("expected ErrPoolExhausted, got %v", err)
		}
	})
}

func TestAllocScopeRootsDynamicStringsAcrossGC(t *testing.T) {
	sc := NewAllocScope(DefaultScopeConfig())
	defer func() { _ = sc.Close() }()

	clauses := make([]*Clause, 0, 100)
	for i := 0; i < 100; i++ {
		// Dynamically allocate string backing arrays on the Go heap.
		name := fmt.Sprintf("dyn_var_%04d_payload", i)
		c, err := sc.NewClause(Literal{Variable: name, Negated: i%2 == 1})
		if err != nil {
			t.Fatalf("NewClause failed: %v", err)
		}
		clauses = append(clauses, c)
	}
	if sc.Stats().RootedNames != 100 {
		t.Fatalf("expected 100 rooted names, got %d", sc.Stats().RootedNames)
	}

	// Force multiple GC cycles and allocate churn to overwrite unrooted Go heap memory.
	for round := 0; round < 5; round++ {
		junk := make([][]byte, 200)
		for i := range junk {
			junk[i] = []byte(fmt.Sprintf("overwrite_heap_%d_%d", round, i))
		}
		runtime.GC()
		runtime.KeepAlive(junk)
	}

	for i, c := range clauses {
		want := fmt.Sprintf("dyn_var_%04d_payload", i)
		if len(c.Literals) != 1 || c.Literals[0].Variable != want {
			t.Fatalf("clause %d string corrupted across GC: got %q, want %q", i, c.Literals[0].Variable, want)
		}
	}
}

func TestCDCLSolverConflictLimitAndScopeIsolation(t *testing.T) {
	// Verify conflict-limit exhaustion returns ErrConflictLimit, NOT UNSAT.
	solver := NewCDCLSolver()
	defer func() { _ = solver.Close() }()
	solver.walkSolver = nil // force CDCL path
	solver.conflictLimit = 1

	// 3-pigeonhole UNSAT instance requires multiple conflicts to prove UNSAT.
	cnf := NewCNF()
	cnf.AddClause(NewClause(plit("p1h1"), plit("p1h2")))
	cnf.AddClause(NewClause(plit("p2h1"), plit("p2h2")))
	cnf.AddClause(NewClause(plit("p3h1"), plit("p3h2")))
	cnf.AddClause(NewClause(nlit("p1h1"), nlit("p2h1")))
	cnf.AddClause(NewClause(nlit("p1h1"), nlit("p3h1")))
	cnf.AddClause(NewClause(nlit("p2h1"), nlit("p3h1")))
	cnf.AddClause(NewClause(nlit("p1h2"), nlit("p2h2")))
	cnf.AddClause(NewClause(nlit("p1h2"), nlit("p3h2")))
	cnf.AddClause(NewClause(nlit("p2h2"), nlit("p3h2")))

	res := solver.SolveWithTimeout(cnf, 2*time.Second)
	if !errors.Is(res.Error, ErrConflictLimit) {
		t.Fatalf("expected ErrConflictLimit, got sat=%v err=%v", res.Satisfiable, res.Error)
	}
	if res.Satisfiable {
		t.Fatalf("conflict-limited solve must not claim satisfiable")
	}
}

func TestCDCLSolverEmptyClauseIsUnsat(t *testing.T) {
	sc := NewAllocScope(DefaultScopeConfig())
	defer func() { _ = sc.Close() }()
	cnf, err := sc.NewCNF()
	if err != nil {
		t.Fatal(err)
	}
	empty, err := sc.NewClause()
	if err != nil {
		t.Fatal(err)
	}
	cnf.AddClause(empty)
	solver, err := NewCDCLSolverWithScope(sc)
	if err != nil {
		t.Fatal(err)
	}
	res := solver.SolveWithTimeout(cnf, time.Second)
	if res.Error != nil || res.Satisfiable {
		t.Fatalf("empty clause must be UNSAT with nil error, got sat=%v err=%v", res.Satisfiable, res.Error)
	}
}

func TestIndependentCDCLSolversConcurrentIsolation(t *testing.T) {
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := range 15 {
				if err := solveIsolatedCNF(worker, iter); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func solveIsolatedCNF(worker, iter int) (err error) {
	scope := NewAllocScope(DefaultScopeConfig())
	defer func() { err = errors.Join(err, scope.Close()) }()
	cnf, err := scope.NewCNF()
	if err != nil {
		return err
	}
	defer recoverClauseAllocation(&err)
	a, b := fmt.Sprintf("w%d_i%d_a", worker, iter), fmt.Sprintf("w%d_i%d_b", worker, iter)
	cnf.AddClause(scope.mustClause(plit(a), plit(b)))
	cnf.AddClause(scope.mustClause(nlit(a)))
	solver, err := NewCDCLSolverWithScope(scope)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, solver.Close()) }()
	res := solver.SolveWithTimeout(cnf, 2*time.Second)
	if res.Error != nil || !res.Satisfiable || res.Assignment[a] || !res.Assignment[b] {
		return fmt.Errorf("worker %d iter %d: unexpected result %+v", worker, iter, res)
	}
	return nil
}

func TestCallerOwnedCNFSurvivesSolverCloseAfterCompactionAndInprocessing(t *testing.T) {
	t.Run("deleteClauses_on_heap_cnf", checkCallerCNFCompaction)

	t.Run("inprocess_subsumption_and_bve_on_caller_cnf", checkCallerCNFInprocessing)
}

func checkCallerCNFCompaction(t *testing.T) {
	cnf := &CNF{}
	cnf.AddClause(&Clause{Literals: []Literal{plit("a")}})
	s := NewCDCLSolver()
	s.cnf = cnf
	s.maxLearnedSize = -1
	s.deleteClauses()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if len(cnf.Clauses) != 1 || cnf.Clauses[0].Literals[0].Variable != "a" {
		t.Fatalf("caller-owned CNF corrupted after Close: %+v", cnf.Clauses)
	}
}

func checkCallerCNFInprocessing(t *testing.T) {
	callerScope := NewAllocScope(DefaultScopeConfig())
	defer func() { _ = callerScope.Close() }()
	cnf, err := callerScope.NewCNF()
	if err != nil {
		t.Fatal(err)
	}
	cnf.AddClause(callerScope.mustClause(plit("a"), plit("b")))
	cnf.AddClause(callerScope.mustClause(plit("a"), nlit("b")))
	cnf.AddClause(callerScope.mustClause(plit("c")))

	s := NewCDCLSolver()
	if _, err := s.inprocessor.Inprocess(cnf, make(Assignment), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Reading every surviving clause, literal, and variable must remain valid after s.Close().
	for _, cl := range cnf.Clauses {
		for _, lit := range cl.Literals {
			if lit.Variable == "" {
				t.Fatalf("unexpected empty variable after solver Close")
			}
		}
	}
	for _, v := range cnf.Variables {
		if v == "" {
			t.Fatalf("unexpected empty CNF variable after solver Close")
		}
	}
}

func TestTautologicalClauseNotTruncatedToUnitOrUnsat(t *testing.T) {
	c := NewClause(plit("a"), plit("a"), nlit("a"), nlit("a"), plit("b"))
	if !c.IsTautology() {
		t.Fatalf("expected tautology, got %v", c.Literals)
	}
	if len(c.Literals) != 3 {
		t.Fatalf("expected 3 deduplicated literals [a, ¬a, b], got %v", c.Literals)
	}

	for _, disableWalk := range []bool{false, true} {
		cnf := NewCNF()
		cnf.AddClause(NewClause(nlit("a")))
		cnf.AddClause(NewClause(plit("a"), nlit("a")))
		s := NewCDCLSolver()
		if disableWalk {
			s.walkSolver = nil
		}
		res := s.SolveWithTimeout(cnf, time.Second)
		_ = s.Close()
		if res.Error != nil || !res.Satisfiable || res.Assignment["a"] {
			t.Fatalf("disableWalk=%v: expected SAT with a=false, got sat=%v err=%v assign=%v",
				disableWalk, res.Satisfiable, res.Error, res.Assignment)
		}
	}
}

func TestCDCLForeignClausesSurviveCopyAndGC(t *testing.T) {
	scope := NewAllocScope(DefaultScopeConfig())
	defer func() { _ = scope.Close() }()
	solver := NewCDCLSolver()
	cnf, err := scope.NewCNF()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 65 {
		cnf.AddClause(&Clause{Literals: []Literal{plit(fmt.Sprintf("foreign_clause_%d", i))}})
	}
	runtime.GC()
	result := solver.Solve(cnf)
	_ = solver.Close()
	runtime.GC()
	if result.Error != nil || !result.Satisfiable || len(result.Assignment) != len(cnf.Clauses) {
		t.Fatalf("unexpected solve: %+v", result)
	}
	for i, clause := range cnf.Clauses {
		name := fmt.Sprintf("foreign_clause_%d", i)
		if clause.Literals[0].Variable != name || !result.Assignment[name] {
			t.Fatalf("foreign clause or detached model lost %q", name)
		}
	}
}

func TestCDCLIncrementalClauseSurvivesSourceScope(t *testing.T) {
	solver := NewCDCLSolver()
	defer func() { _ = solver.Close() }()
	cnf := &CNF{}
	cnf.AddClause(&Clause{Literals: []Literal{plit("a")}})
	if !solver.Solve(cnf).Satisfiable {
		t.Fatal("expected original formula to be SAT")
	}
	scope := NewAllocScope(DefaultScopeConfig())
	clause := scope.mustClause(nlit("a"), nlit("a"))
	if err := solver.AddClause(clause); err != nil {
		t.Fatal(err)
	}
	_ = scope.Close()
	result := solver.Solve(cnf)
	if result.Error != nil || result.Satisfiable {
		t.Fatalf("expected UNSAT after adding a conflicting clause: %+v", result)
	}
}

func TestCDCLDifferentialWithInprocessingAndRestart(t *testing.T) {
	for seed := range 64 {
		cnf := differentialCNF(seed)
		want := exhaustiveSAT(cnf)
		for _, initial := range []bool{false, true} {
			checkCDCLDifferential(t, cnf, want, initial)
		}
	}
}

func differentialCNF(seed int) *CNF {
	vars := []string{"a", "b", "c", "d"}
	cnf := &CNF{Variables: vars}
	x := uint32(seed + 1)
	for range 12 {
		x = x*1664525 + 1013904223
		p := Literal{Variable: vars[(x>>21)&3], Negated: x&(1<<19) != 0}
		q := Literal{Variable: vars[(x>>25)&3], Negated: x&(1<<23) != 0}
		r := Literal{Variable: vars[(x>>29)&3], Negated: x&(1<<31) != 0}
		cnf.AddClause(&Clause{Literals: []Literal{p, q, r}})
	}
	return cnf
}

func exhaustiveSAT(cnf *CNF) bool {
	for mask := range 1 << len(cnf.Variables) {
		a := make(Assignment)
		for i, name := range cnf.Variables {
			a[name] = mask&(1<<i) != 0
		}
		if modelSatisfiesCNF(a, cnf) {
			return true
		}
	}
	return false
}

func modelSatisfiesCNF(a Assignment, cnf *CNF) bool {
	for _, clause := range cnf.Clauses {
		if !oracleClauseValue(clause.Literals, a) {
			return false
		}
	}
	return true
}

func checkCDCLDifferential(t *testing.T, cnf *CNF, want, initial bool) {
	t.Helper()
	s := NewCDCLSolver()
	s.walkSolver = nil
	s.inprocessConfig.EnableInitialInprocess = initial
	s.inprocessConfig.EnableFailedLitProbing = initial
	s.restartStrategy = restartOnEveryConflict{}
	result := s.SolveWithTimeout(cnf, time.Second)
	_ = s.Close()
	if result.Error != nil || result.Satisfiable != want {
		t.Fatalf("inprocessing=%v CNF=%v want SAT=%v got %+v", initial, cnf, want, result)
	}
	if result.Satisfiable && !modelSatisfiesCNF(result.Assignment, cnf) {
		t.Fatalf("inprocessing=%v model %v violates input %v", initial, result.Assignment, cnf)
	}
}

type restartOnEveryConflict struct{}

func (restartOnEveryConflict) ShouldRestart(SolverStatistics) bool { return true }
func (restartOnEveryConflict) OnRestart()                          {}
func (restartOnEveryConflict) Reset()                              {}
func (restartOnEveryConflict) Name() string                        { return "always" }

func releaseTestClauseSlots(t *testing.T, pool *segmentedClausePool, allocated []*Clause) {
	t.Helper()
	// Free in reverse order across segments to verify owner routing.
	for i := len(allocated) - 1; i >= 0; i-- {
		owned, err := pool.free(allocated[i])
		if err != nil {
			t.Fatalf("free #%d failed: %v", i, err)
		}
		if !owned {
			t.Fatalf("clause #%d reported not owned", i)
		}
	}
	if got := pool.stats().LiveSlots; got != 0 {
		t.Fatalf("expected 0 live slots after free, got %d", got)
	}
}

func reuseTestClauseSlots(t *testing.T, pool *segmentedClausePool, count, createdBeforeFree int) {
	t.Helper()
	// Re-allocating the same count must reuse existing segments without creating new ones.
	reused := make([]*Clause, 0, count)
	for i := 0; i < count; i++ {
		c, err := pool.allocate()
		if err != nil {
			t.Fatalf("re-allocate #%d failed: %v", i, err)
		}
		if c.ID != 0 {
			t.Fatalf("reused clause was not zeroed: ID=%d", c.ID)
		}
		reused = append(reused, c)
	}
	if got := pool.stats().TotalSegmentsCreated; got != createdBeforeFree {
		t.Fatalf("expected slot reuse without new segments: created=%d, want %d", got, createdBeforeFree)
	}
}

func checkTestClausePoolResetAndClose(t *testing.T, pool *segmentedClausePool, createdBeforeFree int) {
	t.Helper()
	if err := pool.reset(); err != nil {
		t.Fatal(err)
	}
	if stats := pool.stats(); stats.LiveSegments != 1 || stats.LiveSlots != 0 {
		t.Fatalf("unexpected stats after reset: %+v", stats)
	}
	if c, err := pool.allocate(); err != nil || c == nil || pool.stats().TotalSegmentsCreated != createdBeforeFree {
		t.Fatalf("warm allocation: clause=%v err=%v stats=%+v", c, err, pool.stats())
	}
	checkTestClausePoolClosed(t, pool)
}

func checkTestClausePoolClosed(t *testing.T, pool *segmentedClausePool) {
	t.Helper()
	for range 2 {
		if err := pool.close(); err != nil {
			t.Fatal(err)
		}
	}
	if stats := pool.stats(); stats.LiveSegments != 0 || stats.ReservedBytes != 0 {
		t.Fatalf("close left reserved segments: %+v", stats)
	}
	if _, err := pool.allocate(); !errors.Is(err, memory.ErrFreelistFreed) {
		t.Fatalf("expected ErrFreelistFreed after close, got %v", err)
	}
}

func checkOversizedArenaPool(t *testing.T) {
	t.Helper()
	// Oversized single allocation in fresh pool must be freed on reset.
	over := newSegmentedArenaPool(256, 0)
	defer func() { _ = over.close() }()
	if _, err := over.Allocate(1024); err != nil {
		t.Fatalf("oversized allocate failed: %v", err)
	}
	if over.stats().ReservedBytes < 1024 {
		t.Fatalf("expected oversized reservation, got %+v", over.stats())
	}
	if err := over.reset(); err != nil {
		t.Fatalf("oversized reset failed: %v", err)
	}
	if over.stats().LiveSegments != 0 || over.stats().ReservedBytes != 0 {
		t.Fatalf("oversized segment 0 should be released on reset: %+v", over.stats())
	}

	// Close frees all segments and rejects subsequent Allocate.
}

func checkTestArenaPoolClosed(t *testing.T, pool *segmentedArenaPool) {
	t.Helper()
	if err := pool.close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	if _, err := pool.Allocate(64); !errors.Is(err, memory.ErrPoolFreed) {
		t.Fatalf("expected ErrPoolFreed after close, got %v", err)
	}
}

func checkTestArenaPoolReset(t *testing.T, pool *segmentedArenaPool) {
	t.Helper()
	// Reset must drop overflow segments and keep segment 0 warm.
	if err := pool.reset(); err != nil {
		t.Fatalf("reset failed: %v", err)
	}
	st := pool.stats()
	if st.LiveSegments != 1 || st.ReservedBytes != 256 || st.AllocatedBytes != 0 {
		t.Fatalf("unexpected stats after reset: %+v", st)
	}
}
