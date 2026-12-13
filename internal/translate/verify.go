package translate

import (
	"cmp"
	"fmt"
	"slices"
)

// verify proves, on the host code of a block, what state.go and
// translate.go promise, before the block is placed in executable
// memory. It does not trust the translator: a fault there that breaks a
// promise refuses the block (kwemu then runs its first instruction),
// where it would otherwise let the guest reach host memory, see a host
// address, jump out of the code or run without end. It follows the
// code's control flow and the kind of value each general register
// holds (a guest value, the state pointer, the budget, or one step of a
// TLB check), and refuses
//
//   - an instruction that is none of the translator's forms, or a copied
//     data-processing instruction the decoder would not translate;
//   - any instruction that names x18, x28, x29 or sp, or writes x25;
//     x26 is written only by adding to or subtracting from itself;
//   - a branch out of the block other than the ones translateBlock lists
//     as branches to the stubs and the branches through a link slot of
//     a number below the CPU's count of slots (whose content the CPU
//     and the unlinked stub keep: a block's start or that stub), another
//     indirect branch, or code that falls off the block's end;
//   - a cycle that does not pass the charge of the budget at the
//     block's start (a subtraction of at least 1 from x26 followed by a
//     test that exits when it went negative);
//   - an access of host memory other than to the guest registers and
//     TPIDR_EL0 in the state, the interrupt word through its pointer in
//     the state, a TLB set at an index of tlbBits bits, and the guest's
//     memory through a host address formed from a TLB entry's page and
//     the access's offset in its page (its address's bits 0-11), after
//     that entry's tag matched the page of the access's first and last
//     byte (a store with the write half of the entry), in either way of
//     the entry's set. With the CPU's TLB holding only pages of the
//     guest's memory, and 0 in emptied entries, that keeps an access
//     within those pages (and the bytes after one) even where the
//     processor speculates past a mispredicted tag check;
//   - an access list (sites) that maps a word to no instruction of the
//     block, which Run would charge wrongly at a TLB miss;
//   - a value the guest may see (a guest register, the guest's memory,
//     the pc an exit or dispatch takes) that is not a guest value:
//     guest values are those loaded from guest registers, the guest's
//     memory or NZCV, constants, and what copied instructions compute
//     from guest values.
//
// The stubs (stubs_unix_arm64.go) are not code of a block: they are made once, by
// fixed code, and tested on their own.
func verify(pc uint64, t translation, links int) error {
	var v verifier
	return v.check(pc, t, links)
}

// kind is what a general register holds.
type kind uint8

const (
	kUnknown    kind = iota // anything: not to be read
	kGuest                  // a guest value (ver: which write of t0, for t0's; last: t2 = t0 + last)
	kState                  // the state pointer (x25)
	kBudget                 // the budget (x26)
	kIRQPtr                 // the interrupt word's host address
	kIRQ                    // the interrupt word
	kIndex                  // a TLB set's index, of t0 (ver)
	kEntry                  // S + index*64 (ver)
	kTag                    // a TLB entry's tag (ver, woff)
	kPage                   // a TLB entry's page (ver, woff), not yet checked
	kCompare                // tag ^ (t0 + last) >> 12 (ver, woff, last): 0 on a match
	kChecked                // kPage whose tag matched: it plus t0's offset in its page is in the guest's memory for last+1 bytes
	kHostAddr               // kChecked with t0's offset in its page
	kOffset                 // t0's offset in its page (ver)
	kCode                   // a host address in the block: ver is the word index
	kLinks                  // the link slots' address (miscLinks)
	kSlot                   // the address of link slot cval of kLinks
	kLinkTarget             // what a link slot holds: a block's address, or the unlinked stub's
)

type value struct {
	k    kind
	ver  int32 // the write of t0 it derives from; -1 none
	last int32 // kGuest of t2: t2 = t0 + last; kCompare, kChecked, kHostAddr: bytes-1 checked
	woff int16 // where in the TLB set: tlbOffset + 16 (write half) + 32 (second way)
	// known: a constant of MOVZ and MOVK, cval.
	known bool
	cval  uint64
}

var (
	unknown = value{k: kUnknown, ver: -1, last: -1}
	guest   = value{k: kGuest, ver: -1, last: -1}
)

// The words of the TLB check's steps (translate.go, tlbCheck), and of
// the prologue's first two.
var (
	wIndex      = word(func(a *asm) { a.ubfx(t1, t0, 12, tlbBits) })
	wEntry      = word(func(a *asm) { a.addReg(t1, regS, t1, 6) })
	wLoadRead   = word(func(a *asm) { a.ldpX(t3, t1, t1, tlbOffset) })
	wLoadWrit   = word(func(a *asm) { a.ldpX(t3, t1, t1, tlbOffset+16) })
	wLoadRead1  = word(func(a *asm) { a.ldpX(t3, t1, t1, tlbOffset+32) })
	wLoadWrit1  = word(func(a *asm) { a.ldpX(t3, t1, t1, tlbOffset+48) })
	wCompare    = word(func(a *asm) { a.eorLSR(t3, t3, t2, 12) })
	wHostAddr   = word(func(a *asm) { a.insertPageOffset(t1, t0) })
	wOffset     = word(func(a *asm) { a.pageOffset(t2, t0) })
	wSlot       = word(func(a *asm) { a.addReg(t0, t0, t1, 4) })
	wSlotLoad   = word(func(a *asm) { a.ldrImm(3, t0, t0, 0) })
	wSlotBranch = word(func(a *asm) { a.br(t0) })
	wIRQ        = word(func(a *asm) { a.ldrImm(2, t0, t0, 0) })
)

func word(f func(*asm)) uint32 {
	var a asm
	f(&a)
	return a.w[0]
}

// regs is what the general registers hold. Only the scratch registers
// change: the guest's homes always hold guest values (a write of one
// must be of a guest value), x25 the state pointer, x26 the budget, and
// the others nothing a block may read.
type regs struct {
	s [4]value // t0, t1, t2, t3
}

func scratchIndex(g uint32) int {
	switch reg(g) {
	case t0:
		return 0
	case t1:
		return 1
	case t2:
		return 2
	case t3:
		return 3
	}
	return -1
}

func (r *regs) get(g uint32) value {
	if k := scratchIndex(g); k >= 0 {
		return r.s[k]
	}
	switch {
	case isHome(g):
		return guest
	case reg(g) == regS:
		return value{k: kState, ver: -1, last: -1}
	case reg(g) == regBudget:
		return value{k: kBudget, ver: -1, last: -1}
	}
	return unknown
}

// set records a write of x to g; a write of a home is of a guest value
// (the callers check it), of anything else not done by blocks (refused
// before).
func (r *regs) set(g uint32, x value) {
	if k := scratchIndex(g); k >= 0 {
		r.s[k] = x
	}
}

func (r *regs) join(o *regs) bool {
	changed := false
	for i := range r.s {
		a, b := r.s[i], o.s[i]
		if a == b {
			continue
		}
		var j value
		if a.k == kGuest && b.k == kGuest {
			j = guest
		} else {
			j = unknown
		}
		if r.s[i] != j {
			r.s[i] = j
			changed = true
		}
	}
	return changed
}

type dfsFrame struct{ i, next int }

type verifier struct {
	links   int // link slots there are (CPU.links)
	pc      uint64
	t       translation
	words   []uint32
	stub    []int8     // per word: the stub a branch to a stub goes to, or -1
	in      []regs     // the registers at each word, joined over its paths
	has     []bool     // in holds some path's registers
	succ    [][]int    // where control goes after each word
	cycSucc [][]int    // succ without edges into word 0, reused by cycles
	flat    []int      // backing storage for succ and cycSucc, reused
	color   []uint8    // DFS colors, reused by cycles
	stack   []dfsFrame // DFS stack, reused by cycles
	work    []int      // worklist, reused by run
	queued  []bool     // worklist membership, reused by run
	edges   []edge     // step's result, reused
}

func growSlice[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n)
	}
	return s[:n]
}

func (v *verifier) check(pc uint64, t translation, links int) error {
	v.pc = pc
	v.t = t
	v.words = t.words
	v.links = links
	return v.run()
}

func (v *verifier) fail(i int, format string, args ...any) error {
	w := uint32(0)
	if i >= 0 && i < len(v.words) {
		w = v.words[i]
	}
	return fmt.Errorf("translate: block at %#x refused at word %d (%#08x): %s", v.pc, i, w, fmt.Sprintf(format, args...))
}

func isHome(r uint32) bool { return r < 32 && home[r] == reg(r) }
func isScratch(r uint32) bool {
	return r == uint32(t0) || r == uint32(t1) || r == uint32(t2) || r == uint32(t3)
}

// forbidden are registers no block names (31 is checked per field).
func forbidden(r uint32) bool { return r == 18 || r == 28 || r == 29 }

func (v *verifier) run() error {
	n := len(v.words)
	if n < 3 {
		return v.fail(-1, "no prologue")
	}
	v.stub = growSlice(v.stub, n)
	for i := range v.stub {
		v.stub[i] = -1
	}
	for _, r := range v.t.refs {
		if r.at < 0 || r.at >= n || v.words[r.at] != 0x14000000 {
			return v.fail(r.at, "a stub branch that is not a placeholder B")
		}
		v.stub[r.at] = int8(r.stub)
	}
	if err := v.prologue(); err != nil {
		return err
	}
	if err := v.sites(); err != nil {
		return err
	}
	if err := v.cycles(); err != nil {
		return err
	}
	// Forward data flow from word 0.
	v.in = growSlice(v.in, n)
	v.has = growSlice(v.has, n)
	clear(v.has)
	for k := range v.in[0].s {
		v.in[0].s[k] = unknown
	}
	v.has[0] = true
	v.work = append(v.work[:0], 0)
	v.queued = growSlice(v.queued, n)
	clear(v.queued)
	v.queued[0] = true
	for len(v.work) > 0 {
		i := v.work[len(v.work)-1]
		v.work = v.work[:len(v.work)-1]
		v.queued[i] = false
		outs, err := v.step(i, v.in[i])
		if err != nil {
			return err
		}
		for _, o := range outs {
			if o.to < 0 {
				continue
			}
			if !v.has[o.to] {
				v.in[o.to] = o.r
				v.has[o.to] = true
			} else if !v.in[o.to].join(&o.r) {
				continue
			}
			if !v.queued[o.to] {
				v.queued[o.to] = true
				v.work = append(v.work, o.to)
			}
		}
	}
	return nil
}

// prologue checks the block's first two words: the charge of the budget.
func (v *verifier) prologue() error {
	w := v.words
	// SUB x26, x26, #n, unshifted, n the block's instructions (Run gives
	// back what was not retired from that count)
	if w[0]&0xffc003ff != 0xd1000000|uint32(regBudget)<<5|uint32(regBudget) || int(bits(w[0], 21, 10)) != v.t.n || v.t.n == 0 {
		return v.fail(0, "no charge of the block's instructions at the start")
	}
	if w[1]&0xfff8001f != 0xb7f80000|uint32(regBudget) {
		return v.fail(1, "no test of the budget after its charge that exits on a negative budget")
	}
	// The test's branch goes to the budget's exit: ADR x17 of the block's
	// start, then B stubBudget.
	t := 1 + int(sext(uint64(bits(w[1], 18, 5)), 14))
	if a, ok := v.adrTarget(t, t1); t < 2 || t+1 >= len(w) || !ok || a != 0 || int(v.stub[t+1]) != stubBudget {
		return v.fail(1, "the test of the budget does not branch to the budget's exit")
	}
	return nil
}

// cycles checks that every cycle passes word 0: with the edges into
// word 0 left out, the control flow has none.
func (v *verifier) cycles() error {
	n := len(v.words)
	// A word has at most two successors: two words of flat each.
	v.succ = growSlice(v.succ, n)
	v.cycSucc = growSlice(v.cycSucc, n)
	v.flat = growSlice(v.flat, 4*n)
	succ := v.cycSucc
	flat := v.flat
	for i := range v.words {
		ts, err := v.targets(i, flat[2*i:2*i:2*i+2])
		if err != nil {
			return err
		}
		v.succ[i] = ts
		succ[i] = flat[2*n+2*i : 2*n+2*i : 2*n+2*i+2]
		for _, t := range ts {
			if t != 0 {
				succ[i] = append(succ[i], t)
			}
		}
	}
	const (
		white = iota
		grey
		black
	)
	v.color = growSlice(v.color, n)
	clear(v.color)
	color := v.color
	// An iterative depth-first search: a stack of (word, next successor).
	stack := v.stack[:0]
	for root := range n {
		if color[root] != white {
			continue
		}
		color[root] = grey
		stack = append(stack[:0], dfsFrame{root, 0})
		for len(stack) > 0 {
			f := &stack[len(stack)-1]
			if f.next == len(succ[f.i]) {
				color[f.i] = black
				stack = stack[:len(stack)-1]
				continue
			}
			s := succ[f.i][f.next]
			f.next++
			switch color[s] {
			case grey:
				v.stack = stack[:0]
				return v.fail(f.i, "a cycle that does not pass the charge of the budget")
			case white:
				color[s] = grey
				stack = append(stack, dfsFrame{s, 0})
			}
		}
	}
	v.stack = stack[:0]
	return nil
}

// half is the TLB half (tlbOffset: read, tlbOffset+16: write) of a
// place in a set, so that the ways' checks join at the access.
func half(woff int16) int16 { return tlbOffset + (woff-tlbOffset)&16 }

// sites checks the accesses Run maps a TLB miss's exit to (siteAt): in
// the order of their words, one per word, each of an instruction of the
// block, and as many as a block record counts (uint8).
func (v *verifier) sites() error {
	s := v.t.sites
	if len(s) > 255 {
		return v.fail(-1, "%d accesses", len(s))
	}
	for k, x := range s {
		if int(x&0xff) >= v.t.n {
			return v.fail(int(x>>8), "an access of instruction %d of %d", x&0xff, v.t.n)
		}
		if k > 0 && x>>8 <= s[k-1]>>8 {
			return v.fail(int(x>>8), "accesses out of the order of their words")
		}
	}
	return nil
}

// isSite reports whether word w is an access sites lists (in the
// order of their words).
func (v *verifier) isSite(w int) bool {
	_, ok := slices.BinarySearchFunc(v.t.sites, w, func(s uint32, w int) int { return cmp.Compare(int(s>>8), w) })
	return ok
}

// adrTarget is the word an ADR of register d at word i points to.
func (v *verifier) adrTarget(i int, d reg) (int, bool) {
	if i < 0 || i >= len(v.words) {
		return 0, false
	}
	w := v.words[i]
	if w&0x9f000000 != 0x10000000 || w&31 != uint32(d) {
		return 0, false
	}
	off := sext(uint64(bits(w, 23, 5))<<2|uint64(bits(w, 30, 29)), 21)
	if off%4 != 0 {
		return 0, false
	}
	return i + int(off/4), true
}

// targets is where control may go after word i: the next word, branch
// targets in the block; a branch to a stub has none.
func (v *verifier) targets(i int, buf []int) ([]int, error) {
	w := v.words[i]
	n := len(v.words)
	in := func(t int) error {
		if t < 0 || t >= n {
			return v.fail(i, "a branch out of the block")
		}
		return nil
	}
	next := func(buf []int) ([]int, error) {
		if i+1 >= n {
			return nil, v.fail(i, "falls off the end of the block")
		}
		return append(buf, i+1), nil
	}
	switch {
	case w&0xfc000000 == 0x14000000: // B
		if v.stub[i] != -1 {
			return nil, nil
		}
		t := i + int(sext(uint64(w&0x3ffffff), 26))
		return append(buf, t), in(t)
	case w&0xff000010 == 0x54000000, w&0x7e000000 == 0x34000000: // B.cond, CBZ/CBNZ
		t := i + int(sext(uint64(bits(w, 23, 5)), 19))
		if err := in(t); err != nil {
			return nil, err
		}
		nx, err := next(buf)
		return append(nx, t), err
	case w&0x7e000000 == 0x36000000: // TBZ/TBNZ
		t := i + int(sext(uint64(bits(w, 18, 5)), 14))
		if err := in(t); err != nil {
			return nil, err
		}
		nx, err := next(buf)
		return append(nx, t), err
	case w == wSlotBranch: // to a block's start or the unlinked stub
		return nil, nil
	}
	return next(buf)
}

type edge struct {
	to int
	r  regs
}

// step checks word i with registers r, and returns the registers on
// each of its edges.
func (v *verifier) step(i int, r regs) ([]edge, error) {
	w := v.words[i]
	ts := v.succ[i]
	all := func(r regs) []edge {
		e := v.edges[:0]
		for _, t := range ts {
			e = append(e, edge{t, r})
		}
		v.edges = e
		return e
	}
	isGuest := func(g uint32) bool { return g == 31 || r.get(uint32(g)).k == kGuest }
	writable := func(g uint32) bool { return isHome(g) || isScratch(g) }

	// Branches.
	switch {
	case w&0xfc000000 == 0x14000000: // B
		switch stub := int(v.stub[i]); stub {
		case -1:
		case stubExit, stubDispatch:
			// They read x17 as a guest pc; exit also x16, a reason.
			if r.get(uint32(t1)).k != kGuest {
				return nil, v.fail(i, "a branch to a stub with a pc that is no guest value")
			}
			if x := r.get(uint32(t0)); stub == stubExit && (x.k != kGuest || !x.known || x.cval != exitSyscall) {
				// Blocks exit to Go only after an SVC; the other reasons
				// carry host addresses, which their own stubs set.
				return nil, v.fail(i, "an exit with a reason other than exitSyscall")
			}
			return nil, nil
		case stubBudget, stubLoopIRQ:
			// They exit with x17, the block's host address.
			if x := r.get(uint32(t1)); x.k != kCode || x.ver != 0 {
				return nil, v.fail(i, "a block's exit without the block's address")
			}
			return nil, nil
		case stubMiss:
			// It exits with x17, the host address of the access whose
			// second way's check (the CBZ before the ADR) missed.
			x := r.get(uint32(t1))
			if x.k != kCode || !v.isSite(int(x.ver)) {
				return nil, v.fail(i, "a TLB miss's exit without an access's address")
			}
			if i < 2 || v.words[i-2]&0xff00001f != 0xb4000000|uint32(t3) || i-2+int(sext(uint64(bits(v.words[i-2], 23, 5)), 19)) != int(x.ver) {
				return nil, v.fail(i, "a TLB miss's exit naming another access than its check's")
			}
			return nil, nil
		default:
			return nil, v.fail(i, "a branch to stub %d", stub)
		}
		return all(r), nil
	case w&0xff000010 == 0x54000000: // B.cond: on the guest's NZCV
		return all(r), nil
	case w&0x7e000000 == 0x34000000: // CBZ / CBNZ
		g := w & 31
		x := r.get(uint32(g))
		switch {
		case isGuest(g) && !forbidden(g) && (writable(g) || g == 31):
			return all(r), nil
		case g == uint32(t0) && w>>31 == 0 && x.k == kIRQ: // the interrupt check
			return all(r), nil
		case g == uint32(t3) && w>>31 == 1 && x.k == kCompare && w&0x01000000 != 0: // a TLB tag check: CBNZ
			// Falling through, the tag matched: t1's page is checked.
			match := r
			if a := r.get(uint32(t1)); a.k == kPage && a.ver == x.ver && a.woff == x.woff {
				match.set(uint32(t1), value{k: kChecked, ver: x.ver, last: x.last, woff: half(x.woff)})
			}
			v.edges = append(v.edges[:0], edge{ts[0], match}, edge{ts[1], r})
			return v.edges, nil
		case g == uint32(t3) && w>>31 == 1 && x.k == kCompare: // a TLB tag check: CBZ
			// Branching, the tag matched.
			match := r
			if a := r.get(uint32(t1)); a.k == kPage && a.ver == x.ver && a.woff == x.woff {
				match.set(uint32(t1), value{k: kChecked, ver: x.ver, last: x.last, woff: half(x.woff)})
			}
			v.edges = append(v.edges[:0], edge{ts[0], r}, edge{ts[1], match})
			return v.edges, nil
		}
		return nil, v.fail(i, "a compare-and-branch on a register that is no guest value")
	case w&0x7e000000 == 0x36000000: // TBZ / TBNZ
		g := w & 31
		if g == uint32(regBudget) && r.get(uint32(g)).k == kBudget {
			return all(r), nil
		}
		if isGuest(g) && !forbidden(g) && (writable(g) || g == 31) {
			return all(r), nil
		}
		return nil, v.fail(i, "a test-and-branch on a register that is no guest value")
	}

	// The budget: charged once, at the start (prologue).
	if i == 0 {
		return all(r), nil
	}

	// ADR of a word of the block, into x17.
	if w&0x9f000000 == 0x10000000 {
		d := w & 31
		t, ok := v.adrTarget(i, reg(d))
		if !ok || d != uint32(t1) || t < 0 || t >= len(v.words) {
			return nil, v.fail(i, "an ADR that is none of a block's")
		}
		r.set(d, value{k: kCode, ver: int32(t), last: -1})
		return all(r), nil
	}

	// MOVZ / MOVK.
	if w&0xff800000 == 0xd2800000 || w&0xff800000 == 0xf2800000 {
		d := w & 31
		if !writable(d) {
			return nil, v.fail(i, "a move into a register blocks may not write")
		}
		old := r.get(d)
		if w&0xff800000 == 0xf2800000 && old.k != kGuest {
			return nil, v.fail(i, "MOVK into a register that holds no guest value")
		}
		x := guest
		if d == uint32(t0) {
			x.ver = int32(i)
		}
		shift := 16 * bits(w, 22, 21)
		imm := uint64(bits(w, 20, 5)) << shift
		switch {
		case w&0xff800000 == 0xd2800000: // MOVZ
			x.known, x.cval = true, imm
		case old.known: // MOVK of a known constant
			x.known, x.cval = true, old.cval&^(0xffff<<shift)|imm
		}
		r.set(d, x)
		return all(r), nil
	}

	// The interrupt word: LDR Wt, [Xt] through its pointer.
	if w == wIRQ && r.get(uint32(t0)).k == kIRQPtr {
		r.set(uint32(t0), value{k: kIRQ, ver: -1, last: -1})
		return all(r), nil
	}

	// The steps of a TLB check.
	if e, ok, err := v.tlbStep(i, r, all); ok || err != nil {
		return e, err
	}

	// Accesses of the state: a load or store with x25 as its base.
	if w&0x0a000000 == 0x08000000 && bits(w, 9, 5) == uint32(regS) {
		return v.stateAccess(i, r, all)
	}

	// NZCV.
	if w&0xffffffe0 == 0xd53b4200 { // MRS Xt, NZCV
		d := w & 31
		if !writable(d) {
			return nil, v.fail(i, "MRS into a register blocks may not write")
		}
		r.set(uint32(d), guest)
		return all(r), nil
	}
	if w&0xffffffe0 == 0xd51b4200 { // MSR NZCV, Xt
		if !isGuest(w&31) || forbidden(w&31) {
			return nil, v.fail(i, "MSR NZCV of a value that is no guest value")
		}
		return all(r), nil
	}

	// Accesses of the guest's memory.
	if e, ok, err := v.guestAccess(i, r, all); ok || err != nil {
		return e, err
	}

	// An exit through a link slot (translate.go, linkRef). Its ADD is
	// also a copied guest ADD when x16 holds no link slots' address.
	switch {
	case w == wSlot && r.get(uint32(t0)).k == kLinks:
		n := r.get(uint32(t1))
		if !n.known || n.cval >= uint64(v.links) {
			return nil, v.fail(i, "a link slot of no number the CPU has")
		}
		r.set(uint32(t0), value{k: kSlot, ver: -1, last: -1, known: true, cval: n.cval})
		return all(r), nil
	case w == wSlotLoad:
		x := r.get(uint32(t0))
		if x.k != kSlot {
			return nil, v.fail(i, "a load of a link slot at no slot")
		}
		r.set(uint32(t0), value{k: kLinkTarget, ver: -1, last: -1, known: true, cval: x.cval})
		return all(r), nil
	case w == wSlotBranch:
		// The unlinked stub takes x17 as the slot's number.
		x, n := r.get(uint32(t0)), r.get(uint32(t1))
		if x.k != kLinkTarget || !n.known || n.cval != x.cval {
			return nil, v.fail(i, "an indirect branch that is no link slot's")
		}
		return nil, nil
	}

	// A copied data-processing instruction.
	d := decode(w)
	if d.op != opCopy {
		return nil, v.fail(i, "not a form of the translator")
	}
	var writes []uint32
	for _, f := range d.fields {
		g := w >> f.shift & 31
		if g == 31 {
			if f.sp {
				return nil, v.fail(i, "a copied instruction names sp")
			}
			continue
		}
		if forbidden(g) || !writable(g) {
			return nil, v.fail(i, "a copied instruction names x%d", g)
		}
		if f.read && r.get(uint32(g)).k != kGuest {
			return nil, v.fail(i, "a copied instruction reads x%d, which holds no guest value", g)
		}
		if f.write {
			writes = append(writes, g)
		}
	}
	for _, g := range writes {
		x := guest
		if g == uint32(t0) {
			x.ver = int32(i)
		}
		r.set(g, x)
	}
	return all(r), nil
}

// stateAccess checks a load or store with x25 as its base.
func (v *verifier) stateAccess(i int, r regs, all func(regs) []edge) ([]edge, error) {
	w := v.words[i]
	t := w & 31
	var off int64
	var load bool
	switch {
	case w&0xffc00000 == 0xf9400000: // LDR Xt, [x25, #imm]
		off, load = int64(bits(w, 21, 10))*8, true
	case w&0xffc00000 == 0xf9000000: // STR Xt, [x25, #imm]
		off = int64(bits(w, 21, 10)) * 8
	case w&0xffe00c00 == 0xf8400000: // LDUR Xt, [x25, #imm]
		off, load = sext(uint64(bits(w, 20, 12)), 9), true
	case w&0xffe00c00 == 0xf8000000: // STUR Xt, [x25, #imm]
		off = sext(uint64(bits(w, 20, 12)), 9)
	default:
		return nil, v.fail(i, "an access of the state that is not a 64-bit load or store")
	}
	guestSlot := off >= slot(0) && off <= slot(guestSP) && off%8 == 0
	tpidr := off == 8*miscTPIDR
	switch {
	case load && (guestSlot || tpidr):
		if !isHome(t) && !isScratch(t) {
			return nil, v.fail(i, "a load into a register blocks may not write")
		}
		x := guest
		if t == uint32(t0) {
			x.ver = int32(i)
		}
		r.set(t, x)
	case load && off == 8*miscLinks:
		if t != uint32(t0) {
			return nil, v.fail(i, "the link slots' address loaded into x%d", t)
		}
		r.set(t, value{k: kLinks, ver: -1, last: -1})
	case load && off == 8*miscIRQ:
		if t != uint32(t0) {
			return nil, v.fail(i, "the interrupt word's pointer loaded into x%d", t)
		}
		r.set(uint32(t), value{k: kIRQPtr, ver: -1, last: -1})
	case !load && (guestSlot || tpidr):
		if t != 31 && (forbidden(t) || r.get(uint32(t)).k != kGuest) {
			return nil, v.fail(i, "a store into the state of a value that is no guest value")
		}
	default:
		return nil, v.fail(i, "an access of the state at %d", off)
	}
	return all(r), nil
}

// tlbStep checks the steps of a TLB check (translate.go, tlbCheck); ok
// is false for an instruction that is none of them.
func (v *verifier) tlbStep(i int, r regs, all func(regs) []edge) ([]edge, bool, error) {
	w := v.words[i]
	switch {
	case w&0xffc003ff == 0x91000000|uint32(t0)<<5|uint32(t2) && r.get(uint32(t0)).k == kGuest && r.get(uint32(t0)).ver >= 0:
		// ADD x24, x16, #k: the access's last byte. k < 64: the TLB
		// checks a page per access.
		k := bits(w, 21, 10)
		if k >= 64 {
			return nil, true, v.fail(i, "an access of %d bytes", k+1)
		}
		r.set(uint32(t2), value{k: kGuest, ver: r.get(uint32(t0)).ver, last: int32(k)})
		return all(r), true, nil
	case w == wIndex:
		if r.get(uint32(t0)).k != kGuest || r.get(uint32(t0)).ver < 0 {
			return nil, true, v.fail(i, "a TLB index of no access's address")
		}
		r.set(uint32(t1), value{k: kIndex, ver: r.get(uint32(t0)).ver, last: -1})
		return all(r), true, nil
	case w == wEntry:
		if r.get(uint32(t1)).k != kIndex {
			return nil, true, v.fail(i, "a TLB entry of no index")
		}
		r.set(uint32(t1), value{k: kEntry, ver: r.get(uint32(t1)).ver, last: -1})
		return all(r), true, nil
	case w == wLoadRead, w == wLoadWrit, w == wLoadRead1, w == wLoadWrit1:
		if r.get(uint32(t1)).k != kEntry {
			return nil, true, v.fail(i, "a load of a TLB entry at no entry")
		}
		woff := int16(tlbOffset)
		switch w {
		case wLoadWrit:
			woff += 16
		case wLoadRead1:
			woff += 32
		case wLoadWrit1:
			woff += 48
		}
		ver := r.get(uint32(t1)).ver
		r.set(uint32(t3), value{k: kTag, ver: ver, last: -1, woff: woff})
		r.set(uint32(t1), value{k: kPage, ver: ver, last: -1, woff: woff})
		return all(r), true, nil
	case w == wCompare:
		tag, last := r.get(uint32(t3)), r.get(uint32(t2))
		if tag.k != kTag || last.k != kGuest || last.ver != tag.ver || last.last < 0 {
			return nil, true, v.fail(i, "a TLB tag compared with no access's last byte")
		}
		r.set(uint32(t3), value{k: kCompare, ver: tag.ver, last: last.last, woff: tag.woff})
		return all(r), true, nil
	case w == wOffset:
		if r.get(uint32(t0)).k != kGuest || r.get(uint32(t0)).ver < 0 {
			return nil, true, v.fail(i, "a page offset of no access's address")
		}
		r.set(uint32(t2), value{k: kOffset, ver: r.get(uint32(t0)).ver, last: -1})
		return all(r), true, nil
	case w == wHostAddr:
		if c := r.get(uint32(t1)); c.k != kChecked || r.get(uint32(t0)).k != kGuest || r.get(uint32(t0)).ver != c.ver {
			return nil, true, v.fail(i, "a host address of no checked TLB entry")
		}
		c := r.get(uint32(t1))
		c.k = kHostAddr
		r.set(uint32(t1), c)
		return all(r), true, nil
	}
	return nil, false, nil
}

// guestAccess checks a load or store of the guest's memory; ok is false
// for an instruction that is none.
func (v *verifier) guestAccess(i int, r regs, all func(regs) []edge) ([]edge, bool, error) {
	w := v.words[i]
	write := func(g uint32, simd bool) error {
		if simd || g == 31 {
			return nil
		}
		if !isHome(g) && !isScratch(g) {
			return v.fail(i, "a load into a register blocks may not write")
		}
		r.set(uint32(g), guest)
		if g == uint32(t0) {
			return v.fail(i, "a load into the address register")
		}
		return nil
	}
	read := func(g uint32, simd bool) error {
		if simd || g == 31 {
			return nil
		}
		if forbidden(g) || r.get(uint32(g)).k != kGuest {
			return v.fail(i, "a store of a value that is no guest value")
		}
		return nil
	}
	checked := func(c value, store bool, bytes int64) error {
		if store != (c.woff == tlbOffset+16) {
			return v.fail(i, "the TLB half does not match the access")
		}
		if bytes > int64(c.last)+1 {
			return v.fail(i, "an access of %d bytes checked for %d", bytes, c.last+1)
		}
		return nil
	}
	switch {
	case w&0x3b200c00 == 0x38200800: // single register, register offset
		d := decode(w)
		if d.op != opLoadStore || d.mode != modeReg || d.rn != uint32(t1) || d.rm != uint32(t2) || d.option != 3 || d.amount != 0 {
			return nil, true, v.fail(i, "a guest access not through x17 + x24")
		}
		c, o := r.get(uint32(t1)), r.get(uint32(t2))
		if c.k != kChecked || o.k != kOffset || o.ver != c.ver {
			return nil, true, v.fail(i, "a guest access without a TLB check of its address")
		}
		if err := checked(c, !d.load, int64(1)<<d.size); err != nil {
			return nil, true, err
		}
		if d.load {
			if err := write(d.rt, d.simd); err != nil {
				return nil, true, err
			}
		} else if err := read(d.rt, d.simd); err != nil {
			return nil, true, err
		}
		return all(r), true, nil
	case w&0x3b800000 == 0x29000000: // pair, signed offset
		d := decode(w)
		if d.op != opLoadStore || !d.pair || d.mode != modeOffset || d.rn != uint32(t1) {
			return nil, true, v.fail(i, "a pair access not through x17")
		}
		c := r.get(uint32(t1))
		if c.k != kHostAddr {
			return nil, true, v.fail(i, "a pair access without a TLB check of its address")
		}
		bytes := int64(2) << d.size
		if !d.load && d.rt == 31 && d.rt2 == 31 && !d.simd && d.size == 3 {
			// STP XZR, XZR, [x17, #off]: DC ZVA's stores, at whole
			// pairs from the checked address on.
			if d.imm < 0 || d.imm%16 != 0 {
				return nil, true, v.fail(i, "a zeroing store at offset %d", d.imm)
			}
			bytes += d.imm
		} else if d.imm != 0 {
			return nil, true, v.fail(i, "a pair access at an offset")
		}
		if err := checked(c, !d.load, bytes); err != nil {
			return nil, true, err
		}
		if d.load {
			if d.rt == d.rt2 {
				return nil, true, v.fail(i, "a pair load of one register twice")
			}
			if err := write(d.rt, d.simd); err != nil {
				return nil, true, err
			}
			if err := write(d.rt2, d.simd); err != nil {
				return nil, true, err
			}
		} else {
			if err := read(d.rt, d.simd); err != nil {
				return nil, true, err
			}
			if err := read(d.rt2, d.simd); err != nil {
				return nil, true, err
			}
		}
		return all(r), true, nil
	}
	return nil, false, nil
}
