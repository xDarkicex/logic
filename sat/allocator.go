package sat

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unsafe"

	"github.com/xDarkicex/memory"
)

const (
	defaultScopeClausePoolSize  = 256 * 1024
	defaultScopeClauseSlabSize  = 64 * 1024
	defaultScopeClauseShards    = 4
	defaultScopeLitSegmentSize  = 256 * 1024
	defaultScopeScratchSegSize  = 512 * 1024
	defaultScopeWatchSegSize    = 256 * 1024
	defaultGlobalClausePoolSize = 4 * 1024 * 1024
	defaultGlobalClauseSlabSize = 256 * 1024
	defaultGlobalClauseShards   = 16
	defaultGlobalLitSegmentSize = 4 * 1024 * 1024
	defaultGlobalScratchSegSize = 4 * 1024 * 1024
	defaultAlign                = 64
)

var (
	// ErrTimeout indicates a SAT or MaxSAT solve exceeded its time budget.
	ErrTimeout = errors.New("timeout exceeded")
	// ErrConflictLimit indicates a CDCL solve hit its conflict limit before concluding.
	ErrConflictLimit = errors.New("conflict limit exceeded")
	// ErrMaxNodes indicates a MaxSAT search hit its MaxNodes budget before concluding.
	ErrMaxNodes = errors.New("max nodes limit exceeded")
)

// scopeAllocError wraps an internal off-heap allocation error so methods whose
// public interface signatures cannot return an error can unwind cleanly into
// CDCLSolver.SolveWithTimeout without crashing the process.
type scopeAllocError struct {
	err error
}

// rawAllocator is implemented by both *memory.Pool and *segmentedArenaPool.
type rawAllocator interface {
	Allocate(size uint64) ([]byte, error)
}

// SegmentStats reports allocation and segment telemetry for a segmented allocator.
type SegmentStats struct {
	LiveSegments         int
	TotalSegmentsCreated int
	ReservedBytes        uint64
	AllocatedBytes       uint64
	PeakReservedBytes    uint64
	LiveSlots            int
}

// ScopeStats aggregates telemetry across an AllocScope's off-heap pools.
type ScopeStats struct {
	Clauses     SegmentStats
	Literals    SegmentStats
	Scratch     SegmentStats
	Watch       SegmentStats
	RootedNames int
}

// ScopeConfig configures segment sizing and optional segment caps for an AllocScope.
// Zero fields fall back to DefaultScopeConfig().
type ScopeConfig struct {
	ClausePoolSize     uint64
	ClauseSlabSize     uint64
	ClauseShards       int
	ClauseMaxSegments  int
	LitSegmentSize     uint64
	LitMaxSegments     int
	ScratchSegmentSize uint64
	ScratchMaxSegments int
	WatchSegmentSize   uint64
	WatchMaxSegments   int
}

// DefaultScopeConfig returns modest lazy segment defaults for solver and oracle scopes.
func DefaultScopeConfig() ScopeConfig {
	return ScopeConfig{
		ClausePoolSize:     defaultScopeClausePoolSize,
		ClauseSlabSize:     defaultScopeClauseSlabSize,
		ClauseShards:       defaultScopeClauseShards,
		LitSegmentSize:     defaultScopeLitSegmentSize,
		ScratchSegmentSize: defaultScopeScratchSegSize,
		WatchSegmentSize:   defaultScopeWatchSegSize,
	}
}

func defaultGlobalScopeConfig() ScopeConfig {
	return ScopeConfig{
		ClausePoolSize:     defaultGlobalClausePoolSize,
		ClauseSlabSize:     defaultGlobalClauseSlabSize,
		ClauseShards:       defaultGlobalClauseShards,
		LitSegmentSize:     defaultGlobalLitSegmentSize,
		ScratchSegmentSize: defaultGlobalScratchSegSize,
		WatchSegmentSize:   defaultGlobalLitSegmentSize,
	}
}

func normalizeScopeConfig(cfg ScopeConfig) ScopeConfig {
	def := DefaultScopeConfig()
	if cfg.ClausePoolSize == 0 {
		cfg.ClausePoolSize = def.ClausePoolSize
	}
	if cfg.ClauseSlabSize == 0 {
		cfg.ClauseSlabSize = def.ClauseSlabSize
	}
	if cfg.ClauseSlabSize > cfg.ClausePoolSize {
		cfg.ClauseSlabSize = cfg.ClausePoolSize
	}
	if cfg.ClauseShards <= 0 {
		cfg.ClauseShards = def.ClauseShards
	}
	if cfg.LitSegmentSize == 0 {
		cfg.LitSegmentSize = def.LitSegmentSize
	}
	if cfg.ScratchSegmentSize == 0 {
		cfg.ScratchSegmentSize = def.ScratchSegmentSize
	}
	if cfg.WatchSegmentSize == 0 {
		cfg.WatchSegmentSize = def.WatchSegmentSize
	}
	return cfg
}

// segmentedClausePool manages lazily grown memory.ShardedFreeList segments for Clause structs.
type segmentedClausePool struct {
	mu           sync.Mutex
	cfg          memory.FreeListConfig
	numShards    int
	maxSegments  int
	slotSize     uint64
	segments     []*memory.ShardedFreeList
	owners       map[*Clause]*memory.ShardedFreeList
	totalCreated int
	peakReserved uint64
	closed       bool
}

func newSegmentedClausePool(poolSize, slabSize uint64, shards, maxSegments int) *segmentedClausePool {
	slotSize := alignUp(uint64(unsafe.Sizeof(Clause{})), defaultAlign)
	if slabSize < slotSize {
		slabSize = slotSize
	}
	if poolSize < slabSize {
		poolSize = slabSize
	}
	return &segmentedClausePool{
		cfg: memory.FreeListConfig{
			PoolSize:  poolSize,
			SlotSize:  slotSize,
			SlabSize:  slabSize,
			SlabCount: 1,
			Prealloc:  false,
		},
		numShards:   shards,
		maxSegments: maxSegments,
		slotSize:    slotSize,
		owners:      make(map[*Clause]*memory.ShardedFreeList),
	}
}

func (p *segmentedClausePool) allocate() (*Clause, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, memory.ErrFreelistFreed
	}
	if c, ok, err := p.tryAllocateExistingLocked(); ok || err != nil {
		return c, err
	}
	return p.growAndAllocateLocked()
}

func (p *segmentedClausePool) tryAllocateExistingLocked() (*Clause, bool, error) {
	for i := len(p.segments) - 1; i >= 0; i-- {
		seg := p.segments[i]
		slot, err := seg.Allocate()
		if err == nil {
			c := p.initClauseSlotLocked(seg, slot)
			return c, true, nil
		}
		if !errors.Is(err, memory.ErrFreelistExhausted) {
			return nil, false, err
		}
	}
	return nil, false, nil
}

func (p *segmentedClausePool) growAndAllocateLocked() (*Clause, error) {
	if p.maxSegments > 0 && len(p.segments) >= p.maxSegments {
		return nil, memory.ErrFreelistExhausted
	}
	seg, err := memory.NewShardedFreeList(p.cfg, defaultAlign, p.numShards)
	if err != nil {
		return nil, err
	}
	slot, err := seg.Allocate()
	if err != nil {
		_ = seg.Free()
		return nil, err
	}
	p.slotSize = seg.Stats().SlotSize
	p.segments = append(p.segments, seg)
	p.totalCreated++
	return p.initClauseSlotLocked(seg, slot), nil
}

func (p *segmentedClausePool) initClauseSlotLocked(seg *memory.ShardedFreeList, slot []byte) *Clause {
	c := (*Clause)(unsafe.Pointer(&slot[0]))
	*c = Clause{}
	p.owners[c] = seg
	p.updatePeakLocked()
	return c
}

func (p *segmentedClausePool) updatePeakLocked() {
	var reserved uint64
	for _, seg := range p.segments {
		reserved += seg.Stats().Reserved
	}
	if reserved > p.peakReserved {
		p.peakReserved = reserved
	}
}

func (p *segmentedClausePool) owns(c *Clause) bool {
	if c == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.owners[c]
	return ok
}

func (p *segmentedClausePool) free(c *Clause) (bool, error) {
	if c == nil {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false, nil
	}
	seg, ok := p.owners[c]
	if !ok {
		return false, nil
	}
	delete(p.owners, c)
	*c = Clause{}
	return true, seg.Deallocate(p.clauseBytes(c))
}

func (p *segmentedClausePool) clauseBytes(c *Clause) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(c)), p.slotSize)
}

func (p *segmentedClausePool) reset() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.segments) == 0 {
		clear(p.owners)
		return nil
	}
	seg0 := p.segments[0]
	var firstErr error
	for c, seg := range p.owners {
		if seg == seg0 {
			*c = Clause{}
			firstErr = errors.Join(firstErr, seg0.Deallocate(p.clauseBytes(c)))
		}
		delete(p.owners, c)
	}
	for i := 1; i < len(p.segments); i++ {
		firstErr = errors.Join(firstErr, p.segments[i].Free())
		p.segments[i] = nil
	}
	p.segments = p.segments[:1]
	return firstErr
}

func (p *segmentedClausePool) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	clear(p.owners)
	var firstErr error
	for i, seg := range p.segments {
		if seg != nil {
			firstErr = errors.Join(firstErr, seg.Free())
			p.segments[i] = nil
		}
	}
	p.segments = nil
	return firstErr
}

func (p *segmentedClausePool) stats() SegmentStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	var reserved, allocated uint64
	for _, seg := range p.segments {
		st := seg.Stats()
		reserved += st.Reserved
		allocated += st.Allocated
	}
	return SegmentStats{
		LiveSegments:         len(p.segments),
		TotalSegmentsCreated: p.totalCreated,
		ReservedBytes:        reserved,
		AllocatedBytes:       allocated,
		PeakReservedBytes:    p.peakReserved,
		LiveSlots:            len(p.owners),
	}
}

// segmentedArenaPool manages lazily grown memory.Arena segments for variable-size slices.
// Reset keeps segment 0 warm (zero syscalls) and frees overflow segments back to the OS.
type segmentedArenaPool struct {
	mu           sync.Mutex
	segmentSize  uint64
	align        uint64
	maxSegments  int
	segments     []*memory.Arena
	segmentSizes []uint64
	active       int
	totalCreated int
	reserved     uint64
	allocated    uint64
	peakReserved uint64
	closed       bool
}

func newSegmentedArenaPool(segmentSize uint64, maxSegments int) *segmentedArenaPool {
	if segmentSize == 0 {
		segmentSize = defaultScopeLitSegmentSize
	}
	segmentSize = alignUp(segmentSize, defaultAlign)
	return &segmentedArenaPool{
		segmentSize: segmentSize,
		align:       defaultAlign,
		maxSegments: maxSegments,
	}
}

// Allocate returns a size-byte slice backed by an off-heap arena segment.
func (p *segmentedArenaPool) Allocate(size uint64) ([]byte, error) {
	if size == 0 {
		return nil, memory.ErrInvalidSize
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, memory.ErrPoolFreed
	}
	if buf, ok, err := p.tryAllocateActiveLocked(size); ok || err != nil {
		return buf, err
	}
	return p.growAndAllocateLocked(size)
}

func (p *segmentedArenaPool) tryAllocateActiveLocked(size uint64) ([]byte, bool, error) {
	if len(p.segments) == 0 {
		return nil, false, nil
	}
	ptr, err := p.segments[p.active].Alloc(size)
	if err == nil {
		p.allocated += size
		return unsafe.Slice((*byte)(ptr), size), true, nil
	}
	if !errors.Is(err, memory.ErrArenaExhausted) {
		return nil, false, err
	}
	return nil, false, nil
}

func (p *segmentedArenaPool) growAndAllocateLocked(size uint64) ([]byte, error) {
	if p.maxSegments > 0 && len(p.segments) >= p.maxSegments {
		return nil, memory.ErrPoolExhausted
	}
	segSize := p.segmentSize
	aligned := alignUp(size, p.align)
	if aligned > segSize {
		if p.maxSegments > 0 {
			return nil, memory.ErrPoolExhausted
		}
		segSize = aligned
	}
	arena, err := memory.NewArena(segSize, p.align)
	if err != nil {
		return nil, err
	}
	ptr, err := arena.Alloc(size)
	if err != nil {
		_ = arena.Free()
		return nil, err
	}
	p.segments = append(p.segments, arena)
	p.segmentSizes = append(p.segmentSizes, segSize)
	p.active = len(p.segments) - 1
	p.totalCreated++
	p.reserved += segSize
	if p.reserved > p.peakReserved {
		p.peakReserved = p.reserved
	}
	p.allocated += size
	return unsafe.Slice((*byte)(ptr), size), nil
}

func (p *segmentedArenaPool) reset() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.segments) == 0 {
		return nil
	}
	var firstErr error
	for i := 1; i < len(p.segments); i++ {
		firstErr = errors.Join(firstErr, p.segments[i].Free())
		p.reserved -= p.segmentSizes[i]
		p.segments[i] = nil
	}
	p.segments = p.segments[:1]
	p.segmentSizes = p.segmentSizes[:1]
	if p.segmentSizes[0] > p.segmentSize {
		firstErr = errors.Join(firstErr, p.segments[0].Free())
		p.reserved -= p.segmentSizes[0]
		p.segments = nil
		p.segmentSizes = nil
	} else {
		p.segments[0].Reset()
	}
	p.active = 0
	p.allocated = 0
	return firstErr
}

func (p *segmentedArenaPool) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	var firstErr error
	for i, seg := range p.segments {
		if seg != nil {
			firstErr = errors.Join(firstErr, seg.Free())
			p.segments[i] = nil
		}
	}
	p.segments = nil
	p.segmentSizes = nil
	p.reserved = 0
	p.allocated = 0
	p.active = 0
	return firstErr
}

func (p *segmentedArenaPool) stats() SegmentStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return SegmentStats{
		LiveSegments:         len(p.segments),
		TotalSegmentsCreated: p.totalCreated,
		ReservedBytes:        p.reserved,
		AllocatedBytes:       p.allocated,
		PeakReservedBytes:    p.peakReserved,
	}
}

// AllocScope owns segmented off-heap allocators for clauses, literals, scratch
// slices, and watch lists, together with Go-heap string roots so variable names
// stored in off-heap Literal structs remain reachable to Go's garbage collector
// for the lifetime of the scope.
//
// Concurrent allocations are synchronized; Reset and Close require quiescence
// (no concurrent allocations or live references into this scope's memory).
type AllocScope struct {
	clauses  *segmentedClausePool
	literals *segmentedArenaPool
	scratch  *segmentedArenaPool
	watch    *segmentedArenaPool

	rootsMu sync.Mutex
	roots   map[string]string
}

// NewAllocScope constructs an empty, lazily allocated off-heap scope.
func NewAllocScope(cfg ScopeConfig) *AllocScope {
	cfg = normalizeScopeConfig(cfg)
	return &AllocScope{
		clauses:  newSegmentedClausePool(cfg.ClausePoolSize, cfg.ClauseSlabSize, cfg.ClauseShards, cfg.ClauseMaxSegments),
		literals: newSegmentedArenaPool(cfg.LitSegmentSize, cfg.LitMaxSegments),
		scratch:  newSegmentedArenaPool(cfg.ScratchSegmentSize, cfg.ScratchMaxSegments),
		watch:    newSegmentedArenaPool(cfg.WatchSegmentSize, cfg.WatchMaxSegments),
		roots:    make(map[string]string),
	}
}

// RootString interns s in the scope's Go-heap root table so off-heap structs
// referencing the returned string header cannot outlive its backing bytes.
func (s *AllocScope) RootString(name string) string {
	if name == "" {
		return ""
	}
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if canonical, ok := s.roots[name]; ok {
		return canonical
	}
	cloned := strings.Clone(name)
	s.roots[cloned] = cloned
	return cloned
}

// NewClause allocates, sorts, deduplicates, and initializes a Clause owned by s.
func (s *AllocScope) NewClause(literals ...Literal) (*Clause, error) {
	c, err := s.clauses.allocate()
	if err != nil {
		return nil, err
	}
	lits, err := s.prepareClauseLiterals(literals)
	if err != nil {
		_, _ = s.clauses.free(c)
		return nil, err
	}
	c.Literals = lits
	c.Tier = 2
	return c, nil
}

func (s *AllocScope) prepareClauseLiterals(literals []Literal) ([]Literal, error) {
	if len(literals) == 0 {
		return nil, nil
	}
	lits, err := allocSlice[Literal](s.literals, len(literals))
	if err != nil {
		return nil, err
	}
	for _, lit := range literals {
		lits = append(lits, Literal{
			Variable: s.RootString(lit.Variable),
			Negated:  lit.Negated,
		})
	}
	sortLiterals(lits)
	return dedupClauseLiterals(lits), nil
}

func sortLiterals(lits []Literal) {
	sort.Slice(lits, func(i, j int) bool {
		if lits[i].Variable == lits[j].Variable {
			return !lits[i].Negated && lits[j].Negated
		}
		return lits[i].Variable < lits[j].Variable
	})
}

func dedupClauseLiterals(lits []Literal) []Literal {
	unique := lits[:0]
	for _, lit := range lits {
		if len(unique) == 0 || !lit.Equals(unique[len(unique)-1]) {
			unique = append(unique, lit)
		}
	}
	clear(lits[len(unique):])
	return unique
}

// FreeClause returns c to the segment that owns it. It is a no-op if c is nil
// or not owned by s.
func (s *AllocScope) FreeClause(c *Clause) error {
	_, err := s.clauses.free(c)
	return err
}

// NewCNF creates a CNF formula whose clause and variable slices are backed by s.
func (s *AllocScope) NewCNF() (*CNF, error) {
	return s.NewCNFWithCapacity(0, 0)
}

// NewCNFWithCapacity creates a CNF pre-sized for clauseCap clauses and varCap variables.
func (s *AllocScope) NewCNFWithCapacity(clauseCap, varCap int) (*CNF, error) {
	clauses, err := allocSlice[*Clause](s.scratch, clauseCap)
	if err != nil {
		return nil, err
	}
	vars, err := allocSlice[string](s.scratch, varCap)
	if err != nil {
		return nil, err
	}
	return &CNF{
		Clauses:   clauses,
		Variables: vars,
		nextID:    1,
		scope:     s,
	}, nil
}

// Reset reclaims all allocations in s for warm reuse, freeing overflow segments
// back to the operating system and clearing rooted variable names.
// Caller must ensure quiescence.
func (s *AllocScope) Reset() error {
	s.rootsMu.Lock()
	clear(s.roots)
	s.rootsMu.Unlock()
	return errors.Join(
		s.clauses.reset(),
		s.literals.reset(),
		s.scratch.reset(),
		s.watch.reset(),
	)
}

// Close permanently frees every off-heap segment owned by s.
// Safe to call multiple times.
func (s *AllocScope) Close() error {
	s.rootsMu.Lock()
	clear(s.roots)
	s.rootsMu.Unlock()
	return errors.Join(
		s.clauses.close(),
		s.literals.close(),
		s.scratch.close(),
		s.watch.close(),
	)
}

// Stats returns a snapshot of segment and byte usage across s.
func (s *AllocScope) Stats() ScopeStats {
	s.rootsMu.Lock()
	rootCount := len(s.roots)
	s.rootsMu.Unlock()
	return ScopeStats{
		Clauses:     s.clauses.stats(),
		Literals:    s.literals.stats(),
		Scratch:     s.scratch.stats(),
		Watch:       s.watch.stats(),
		RootedNames: rootCount,
	}
}

func (s *AllocScope) mustClause(literals ...Literal) *Clause {
	c, err := s.NewClause(literals...)
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	return c
}

func (s *AllocScope) cloneLiterals(lits []Literal) ([]Literal, error) {
	if len(lits) == 0 {
		return nil, nil
	}
	out, err := allocSlice[Literal](s.literals, len(lits))
	if err != nil {
		return nil, err
	}
	for _, lit := range lits {
		out = append(out, Literal{
			Variable: s.RootString(lit.Variable),
			Negated:  lit.Negated,
		})
	}
	return out, nil
}

func cleanupAllocScope(s *AllocScope) {
	if s != nil {
		_ = s.Close()
	}
}

func alignUp(n, align uint64) uint64 {
	return (n + align - 1) &^ (align - 1)
}

func allocSlice[T any](a rawAllocator, cap int) ([]T, error) {
	if cap <= 0 {
		return nil, nil
	}
	var zero T
	sz := uint64(unsafe.Sizeof(zero)) * uint64(cap)
	buf, err := a.Allocate(sz)
	if err != nil {
		return nil, err
	}
	full := unsafe.Slice((*T)(unsafe.Pointer(unsafe.SliceData(buf))), cap)
	clear(full)
	return full[:0], nil
}

func allocSliceLen[T any](a rawAllocator, n int) ([]T, error) {
	s, err := allocSlice[T](a, n)
	if err != nil {
		return nil, err
	}
	return s[:n], nil
}

func mustAllocSlice[T any](a rawAllocator, cap int) []T {
	s, err := allocSlice[T](a, cap)
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	return s
}

func mustAllocSliceLen[T any](a rawAllocator, n int) []T {
	s, err := allocSliceLen[T](a, n)
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	return s
}

func mustAllocOne[T any](a rawAllocator) *T {
	var zero T
	buf, err := a.Allocate(uint64(unsafe.Sizeof(zero)))
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	ptr := (*T)(unsafe.Pointer(unsafe.SliceData(buf)))
	*ptr = zero
	return ptr
}

func appendScoped[T any](a rawAllocator, s []T, v T) ([]T, error) {
	if len(s) < cap(s) {
		return append(s, v), nil
	}
	newCap := cap(s) * 2
	if newCap < 8 {
		newCap = 8
	}
	next, err := allocSlice[T](a, newCap)
	if err != nil {
		return s, err
	}
	next = append(next, s...)
	return append(next, v), nil
}

func mustAppendScoped[T any](a rawAllocator, s []T, v T) []T {
	next, err := appendScoped(a, s, v)
	if err != nil {
		panic(scopeAllocError{err: err})
	}
	return next
}

func scopeOrDefault(s *AllocScope) *AllocScope {
	if s != nil {
		return s
	}
	initAllocators()
	return defaultScope
}

func cnfOwnerScope(cnf *CNF) *AllocScope {
	if cnf != nil && cnf.scope != nil {
		return cnf.scope
	}
	return scopeOrDefault(nil)
}

func wrapSATError(sentinel error, op, detail string) error {
	return fmt.Errorf("%w: %s (%s)", sentinel, op, detail)
}
