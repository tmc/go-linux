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
//     test that exits when it went negative), or refunds of that charge
//     (additions to x26) that come to as much as the charge on a path;
//   - an exit to Go Run would count wrongly at: a budget exit other than
//     right after the test of its charge (the start's, or a metered
//     block's meter's: one an instruction, each tested), or after a
//     refund; a loop's exit other than right after the test of the
//     interrupt word; a TLB miss's or a step's exit after refunds of as
//     much as its instruction's place;
//   - an access of host memory other than to the guest registers and
//     TPIDR_EL0 in the state, the interrupt word through its pointer in
//     the state, a link slot's address (a load, of a slot below the
//     CPU's count), a page cache (a load), a TLB set at an index of
//     tlbBits bits, and the guest's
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
	return verifyAs(pc, t, links, t.metered)
}

// verifyAs is verify of a translation the CPU runs as metered or not:
// Run's accounting of its exits follows the CPU's record, so the
// translation must be what the record says.
func verifyAs(pc uint64, t translation, links int, metered bool) error {
	v := &verifier{pc: pc, t: t, words: t.words, links: links}
	if t.metered != metered {
		return v.fail(-1, "a translation that is not as metered as it runs")
	}
	return v.run()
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
	kLinkTarget             // what a link slot holds: a block's address, or the unlinked stub's
	kPCTag                  // a page cache's page address (cval: the cache)
	kPCPage                 // a page cache's host page (cval: the cache), not yet checked
	kPCCompare              // kPCTag ^ (t0 | flags) (ver, cval, woff: flags)
	kPCMasked               // kPCCompare masked to the page, flags and alignment (ver, cval, woff, last): 0 on a match
	kFPState                // miscFPState: whether the guest's FPCR and FPSR are the host's
)

type value struct {
	k    kind
	ver  int32 // the write of t0 it derives from; -1 none
	last int32 // kGuest of t2: t2 = t0 + last; kCompare, kChecked, kHostAddr: bytes-1 checked
	woff int16 // where in the TLB set: tlbOffset + 16 (write half) + 32 (second way)
	// known: a constant of MOVZ and MOVK, cval.
	known bool
	cval  uint64
	// fpcr: a guest value ANDed with fpcrBits, which MSR FPCR may write.
	fpcr bool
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
	wSlotBranch = word(func(a *asm) { a.br(t0) })
	wFPCRMask   = word(func(a *asm) { a.andW(t2, 0, fpcrBits) })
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
	s  [4]value // t0, t1, t2, t3
	fp fpState
	// refunded: the most of the block's charge a path gave back.
	refunded int
}

// fpState is what the verifier knows of the host's FPCR and FPSR.
type fpState uint8

const (
	fpUnknown  fpState = iota // either the host's own or the guest's
	fpHostsOwn                // the host's own: miscFPState tested 0 (stubFPLoad may run)
	fpGuests                  // the guest's: stubFPLoad ran, or miscFPState tested 1
)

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
	if o.refunded > r.refunded {
		r.refunded = o.refunded
		changed = true
	}
	if r.fp != o.fp && r.fp != fpUnknown {
		r.fp = fpUnknown
		changed = true
	}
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

type verifier struct {
	links int // link slots there are (CPU.nlinks)
	pc    uint64
	t     translation
	words []uint32
	stub  []int8  // per word: the stub a branch to a stub goes to, or -1
	in    []regs  // the registers at each word, joined over its paths
	has   []bool  // in holds some path's registers
	succ  [][]int // where control goes after each word
	edges []edge  // step's result, reused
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
	v.stub = make([]int8, n)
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
	v.in = make([]regs, n)
	v.has = make([]bool, n)
	for k := range v.in[0].s {
		v.in[0].s[k] = unknown
	}
	v.has[0] = true
	work := []int{0}
	queued := make([]bool, n)
	queued[0] = true
	for len(work) > 0 {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		queued[i] = false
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
			if !queued[o.to] {
				queued[o.to] = true
				work = append(work, o.to)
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
	charge := v.t.n
	if v.t.metered {
		charge = 1 // the first instruction's meter
	}
	if w[0]&0xffc003ff != 0xd1000000|uint32(regBudget)<<5|uint32(regBudget) || int(bits(w[0], 21, 10)) != charge || v.t.n == 0 {
		return v.fail(0, "no charge of the block's instructions at the start")
	}
	if w[1]&0xfff8001f != 0xb7f80000|uint32(regBudget) {
		return v.fail(1, "no test of the budget after its charge that exits on a negative budget")
	}
	// The test's branch goes to the budget's exit: ADR x17 of the block's
	// start, then B stubBudget.
	t := 1 + int(sext(uint64(bits(w[1], 18, 5)), 14))
	if a, ok := v.adrTarget(t, t1); t <= 2 || t+1 >= len(w) || !ok || a != 0 || int(v.stub[t+1]) != stubBudget {
		return v.fail(1, "the test of the budget does not branch to the budget's exit")
	}
	return nil
}

// cycles checks that every cycle passes word 0: with the edges into
// word 0 left out, the control flow has none.
func (v *verifier) cycles() error {
	n := len(v.words)
	// A word has at most two successors: two words of flat each.
	v.succ = make([][]int, n)
	succ := make([][]int, n)
	flat := make([]int, 4*n)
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
	color := make([]uint8, n)
	// An iterative depth-first search: a stack of (word, next successor).
	type frame struct{ i, next int }
	var stack []frame
	for root := range n {
		if color[root] != white {
			continue
		}
		color[root] = grey
		stack = append(stack[:0], frame{root, 0})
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
				return v.fail(f.i, "a cycle that does not pass the charge of the budget")
			case white:
				color[s] = grey
				stack = append(stack, frame{s, 0})
			}
		}
	}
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
	meters := 0
	for k, x := range s {
		if int(x&0xff) >= v.t.n {
			return v.fail(int(x>>8), "an access of instruction %d of %d", x&0xff, v.t.n)
		}
		if k > 0 && x>>8 <= s[k-1]>>8 {
			return v.fail(int(x>>8), "accesses out of the order of their words")
		}
		if w := int(x >> 8); v.t.metered && w < len(v.words) && v.words[w] == wMeter {
			// A meter: one an instruction, in their order, each
			// followed by its test of the budget.
			if int(x&0xff) != meters {
				return v.fail(w, "the meter of instruction %d where %d's is due", x&0xff, meters)
			}
			if w+1 >= len(v.words) || v.words[w+1]&0xfff8001f != 0xb7f80000|uint32(regBudget) {
				return v.fail(w, "a meter without its test of the budget")
			}
			meters++
		}
	}
	if v.t.metered && meters != v.t.n {
		return v.fail(-1, "%d meters for %d instructions", meters, v.t.n)
	}
	return nil
}

// siteInstr is the instruction of site w (isSite).
func (v *verifier) siteInstr(w int) int {
	k, _ := slices.BinarySearchFunc(v.t.sites, w, func(s uint32, w int) int { return cmp.Compare(int(s>>8), w) })
	return int(v.t.sites[k] & 0xff)
}

// wMeter is a metered block's charge of an instruction (translate.go,
// meter), followed by a test of the budget.
var wMeter = word(func(a *asm) { a.subImm(regBudget, regBudget, 1) })

// isMeter reports whether word w is a meter of a metered block: a site
// (of its instruction) that is wMeter.
func (v *verifier) isMeter(w int) bool {
	return v.t.metered && w >= 0 && w < len(v.words) && v.words[w] == wMeter && v.isSite(w)
}

// exitFrom checks an exit's branch at word i: reached from word i-1
// only, an ADR of x17 to word target, itself reached from one word only,
// as that word's branch target (never its fall-through), which it
// returns.
func (v *verifier) exitFrom(i, target int) (int, bool) {
	if i < 1 || !v.onlyFrom(i, i-1) {
		return -1, false
	}
	if t, ok := v.adrTarget(i-1, t1); !ok || t != target {
		return -1, false
	}
	from := -1
	for j, ts := range v.succ {
		if slices.Contains(ts, i-1) {
			if from >= 0 {
				return -1, false
			}
			from = j
		}
	}
	return from, from >= 0 && from+1 != i-1
}

// onlyFrom reports whether word w is reached from word from only.
func (v *verifier) onlyFrom(w, from int) bool {
	for j, ts := range v.succ {
		if j != from && slices.Contains(ts, w) {
			return false
		}
	}
	return true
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
		switch int(v.stub[i]) {
		case -1:
		case stubFPLoad:
			// Returns to where x17 points: the ADR right before it.
			t, ok := v.adrTarget(i-1, t1)
			if !ok {
				return nil, v.fail(i, "a call of stubFPLoad without its return address right before it")
			}
			return append(buf, t), in(t)
		case stubPageCache, stubPageCache + 1, stubPageCache + 2, stubPageCache + 3, stubPageCache + 4, stubPageCache + 5,
			stubPageCache + 6, stubPageCache + 7, stubPageCache + 8, stubPageCache + 9, stubPageCache + 10, stubPageCache + 11:
			// Returns to where x17 points (the ADR right before it), or
			// exits as a TLB miss there.
			t, ok := v.adrTarget(i-1, t1)
			if !ok {
				return nil, v.fail(i, "a call of stubPageCache without its return address right before it")
			}
			return append(buf, t), in(t)
		default:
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
			// They exit with x17, the block's host address (a metered
			// block's budget exits with its meter's), right after the
			// test they are the exit of: a budget exit after the test of
			// its charge (the prologue's, or its meter's), a loop's after
			// the test of the interrupt word. Run gives back the charge
			// at a budget exit (a metered block's: its meter's 1), so no
			// path there may have given back some already.
			x := r.get(uint32(t1))
			meter := stub == stubBudget && v.t.metered && v.isMeter(int(x.ver))
			// A metered block's budget exit names a meter (Run looks its
			// instruction up), even word 0's.
			if x.k != kCode || x.ver != 0 && !meter || stub == stubBudget && v.t.metered && !meter {
				return nil, v.fail(i, "a block's exit without the block's address")
			}
			from, ok := v.exitFrom(i, int(x.ver))
			switch {
			case !ok:
				return nil, v.fail(i, "an exit not right after its address and its test")
			case stub == stubLoopIRQ && (v.words[from]&0xff00001f != 0x35000000|uint32(t0) || r.get(uint32(t0)).k != kIRQ):
				return nil, v.fail(i, "a loop's exit not after the test of the interrupt word")
			case stub == stubBudget && from != int(x.ver)+1:
				return nil, v.fail(i, "a budget exit that is not its charge's test's")
			case stub == stubBudget && r.refunded != 0:
				return nil, v.fail(i, "an exit Run gives the charge back at, after a refund")
			}
			return nil, nil
		case stubStep:
			// It exits for Go to run instruction k, with x17 the address
			// of its own ADR right before, a site of k: Run gives back the
			// charge from k on, as at a TLB miss (the site names the
			// instruction, as an access's does), and Go then runs k, so
			// that the exit always makes progress.
			x := r.get(uint32(t1))
			if t, ok := v.adrTarget(i-1, t1); x.k != kCode || int(x.ver) != i-1 || !ok || t != i-1 || !v.isSite(i-1) || !v.onlyFrom(i, i-1) {
				return nil, v.fail(i, "a step's exit without its site's address right before it")
			}
			if k := v.siteInstr(i - 1); r.refunded != 0 && r.refunded >= k {
				return nil, v.fail(i, "a step's exit after refunds of as much as its instruction's place")
			}
			return nil, nil
		case stubFPLoad:
			// It returns to x17 (the ADR right before, whose target
			// targets gave as this word's successor) with the guest's
			// FPCR and FPSR in the host's, and x16, x24, x27 and x17
			// holding nothing. It saves the host's own first, so they
			// must be the host's own.
			if x := r.get(uint32(t1)); x.k != kCode || len(ts) != 1 || int(x.ver) != ts[0] {
				return nil, v.fail(i, "a call of stubFPLoad without its return address")
			}
			if r.fp != fpHostsOwn {
				return nil, v.fail(i, "a call of stubFPLoad where the FP state may be loaded")
			}
			for _, g := range []reg{t0, t1, t2, t3} {
				r.set(uint32(g), unknown)
			}
			r.fp = fpGuests
			return all(r), nil
		case stubPageCache, stubPageCache + 1, stubPageCache + 2, stubPageCache + 3, stubPageCache + 4, stubPageCache + 5,
			stubPageCache + 6, stubPageCache + 7, stubPageCache + 8, stubPageCache + 9, stubPageCache + 10, stubPageCache + 11:
			// It checks the TLB for an access of its bytes at t0 (a store
			// for the odd ones), fills page cache t3 and returns to x17
			// (the ADR right before, an access's site) with x17 t0's page,
			// checked; or exits as a TLB miss at that site, where Run gives
			// back the charge from its instruction on.
			x, a, c := r.get(uint32(t1)), r.get(uint32(t0)), r.get(uint32(t3))
			if x.k != kCode || len(ts) != 1 || int(x.ver) != ts[0] || !v.isSite(ts[0]) {
				return nil, v.fail(i, "a call of stubPageCache without its access's site to return to")
			}
			if a.k != kGuest || a.ver < 0 || c.k != kGuest || !c.known || c.cval >= uint64(len(pageCacheSlots)) {
				return nil, v.fail(i, "a call of stubPageCache without an access's address and a page cache")
			}
			if k := v.siteInstr(ts[0]); r.refunded != 0 && r.refunded >= k {
				return nil, v.fail(i, "a call of stubPageCache after refunds of as much as its instruction's place")
			}
			write := (stub-stubPageCache)&1 == 1
			woff := int16(tlbOffset)
			if write {
				woff += 16
			}
			r.set(uint32(t1), value{k: kChecked, ver: a.ver, last: int32(1)<<((stub-stubPageCache)/2) - 1, woff: woff})
			r.set(uint32(t2), unknown)
			r.set(uint32(t3), unknown)
			return all(r), nil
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
			// Run gives back the charge from instruction k on (a metered
			// block's: k's 1): with refunds of skipped instructions,
			// which come before k, less than the charge in all.
			if k := v.siteInstr(int(x.ver)); r.refunded != 0 && r.refunded >= k {
				return nil, v.fail(i, "a TLB miss's exit after refunds of as much as its instruction's place")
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
		case g == uint32(t0) && w>>31 == 1 && x.k == kFPState && w&0x01000000 == 0: // CBZ: FP state not loaded
			// Falling through, it is; branching, it is not.
			loaded, own := r, r
			loaded.fp, own.fp = fpGuests, fpHostsOwn
			v.edges = append(v.edges[:0], edge{ts[0], loaded}, edge{ts[1], own})
			return v.edges, nil
		case g == uint32(t3) && w>>31 == 1 && x.k == kPCMasked && w&0x01000000 != 0: // a page cache's check: CBNZ
			// Falling through, t0's page is the cache's: t1, its host
			// page, is checked as a TLB entry's would be.
			match := r
			if p := r.get(uint32(t1)); p.k == kPCPage && p.cval == x.cval {
				woff := int16(tlbOffset)
				if x.woff&pageCacheWritable != 0 {
					woff += 16
				}
				match.set(uint32(t1), value{k: kChecked, ver: x.ver, last: x.last, woff: woff})
			}
			v.edges = append(v.edges[:0], edge{ts[0], match}, edge{ts[1], r})
			return v.edges, nil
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
			// The test after a charge (word 0's, or a meter's), to its
			// exit: on a negative budget, an ADR of x17 to the charge
			// and B stubBudget, out of line (never its fall-through, so
			// that a budget that is not negative goes on).
			t := i + int(sext(uint64(bits(w, 18, 5)), 14))
			if a, ok := v.adrTarget(t, t1); w&0xfff80000 != 0xb7f80000 || i != 1 && !v.isMeter(i-1) || t <= i+1 || !ok || a != i-1 || t+1 >= len(v.words) || int(v.stub[t+1]) != stubBudget {
				return nil, v.fail(i, "a test of the budget other than a charge's, to its exit")
			}
			return all(r), nil
		}
		if isGuest(g) && !forbidden(g) && (writable(g) || g == 31) {
			return all(r), nil
		}
		return nil, v.fail(i, "a test-and-branch on a register that is no guest value")
	}

	// The budget: charged once, at the start (prologue), anew on each
	// pass.
	if i == 0 {
		r.refunded = 0
		return all(r), nil
	}
	// The charge of an instruction of a metered block (translate.go,
	// meter): more of the budget used, never less.
	if v.isMeter(i) {
		return all(r), nil
	}
	// A refund of the charge of instructions a branch skips
	// (translate.go, sideExit): in all less than the charge on any path,
	// so that a pass through the block's start costs at least 1.
	if w&0xffc003ff == 0x91000000|uint32(regBudget)<<5|uint32(regBudget) {
		m := int(bits(w, 21, 10))
		if v.t.metered || m < 1 || r.refunded+m >= v.t.n {
			return nil, v.fail(i, "a refund of the budget of as much as its charge")
		}
		r.refunded += m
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
		if d == 31 { // into XZR: nothing
			return all(r), nil
		}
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

	// The steps of a page cache's check.
	if e, ok, err := v.pageCacheStep(i, r, all); ok || err != nil {
		return e, err
	}

	// A link's load of its slot (translate.go, linkRef): a slot of a
	// number below the CPU's count of slots, whose content the CPU and
	// the unlinked stub keep.
	if w == wLinkLoad {
		n := r.get(uint32(t1))
		if !n.known || n.cval%2 != 0 || n.cval < uint64(linkIndex(0)) || n.cval >= uint64(linkIndex(uint32(min(v.links, maxLinks)))) {
			return nil, v.fail(i, "a link slot of no number the CPU has")
		}
		r.set(uint32(t0), value{k: kLinkTarget, ver: -1, last: -1, known: true, cval: n.cval})
		return all(r), nil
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

	// An instruction that depends on FPCR or sets FPSR runs only with the
	// guest's in the host's (stubFPLoad ran on every path here).
	if fpEnvWord(w) && r.fp != fpGuests {
		return nil, v.fail(i, "a floating-point instruction without the guest's FPCR and FPSR")
	}

	// FPCR and FPSR: the guest's are the host's once stubFPLoad ran. FPCR is written only with the bits
	// kwemu keeps: none enables a trap of the host's.
	if w&0xffffffc0 == 0xd53b4400 { // MRS Xt, FPCR / FPSR
		d := w & 31
		if !writable(d) {
			return nil, v.fail(i, "MRS into a register blocks may not write")
		}
		x := guest
		if d == uint32(t0) {
			x.ver = int32(i)
		}
		r.set(d, x)
		return all(r), nil
	}
	if w&0xfffffc1f == wFPCRMask&^(31<<5) { // AND w24, Wn, #fpcrBits
		if n := bits(w, 9, 5); !isGuest(n) || forbidden(n) {
			return nil, v.fail(i, "FPCR's bits of a value that is no guest value")
		}
		r.set(uint32(t2), value{k: kGuest, ver: -1, last: -1, fpcr: true})
		return all(r), nil
	}
	if w&0xffffffe0 == 0xd51b4400 { // MSR FPCR, Xt
		if x := r.get(w & 31); w&31 != uint32(t2) || !x.fpcr {
			return nil, v.fail(i, "MSR FPCR of a value with bits other than FPCR's")
		}
		return all(r), nil
	}
	if w&0xffffffe0 == 0xd51b4420 { // MSR FPSR, Xt
		if !isGuest(w&31) || forbidden(w&31) {
			return nil, v.fail(i, "MSR FPSR of a value that is no guest value")
		}
		return all(r), nil
	}

	// Accesses of the guest's memory.
	if e, ok, err := v.guestAccess(i, r, all); ok || err != nil {
		return e, err
	}

	// An exit through a link slot (translate.go, linkRef).
	if w == wSlotBranch {
		// The unlinked stub takes x17 as the slot's linkIndex.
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
	// TPIDR_EL0 and the exclusive monitor hold guest values.
	tpidr := off == 8*miscTPIDR || off == 8*miscResvAddr || off == 8*miscResvSize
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
	case load && off == 8*miscFPState:
		if t != uint32(t0) {
			return nil, v.fail(i, "the FP state's word loaded into x%d", t)
		}
		r.set(t, value{k: kFPState, ver: -1, last: -1})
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

// Marks on guest values the page caches' steps make (value.woff).
const (
	markKey = 0x1000 // t0 | flags (pageCache): the key to compare
)

// The words of a page cache's steps (translate.go, pageCache), and the
// flags and bytes of its mask.
var (
	wPCCompare = word(func(a *asm) { a.eorLSR(t3, t3, t2, 0) })
	wPCKey     = map[uint32]uint64{}
	wPCMask    = map[uint32][2]uint64{} // flags, bytes
)

func init() {
	for _, f := range []uint64{pageCacheValid, pageCacheValid | pageCacheWritable} {
		wPCKey[word(func(a *asm) { a.orrImm(t2, t0, f) })] = f
		for n := uint64(1); n <= 32; n *= 2 {
			wPCMask[word(func(a *asm) { a.andImm(t3, t3, ^uint64(0xfff)|f|(n-1)) })] = [2]uint64{f, n}
		}
	}
}

// pageCacheStep checks the steps of a page cache's check (translate.go,
// pageCache); ok is false for an instruction that is none of them. A
// cache's host page counts as checked for t0 once its page address,
// with pageCacheValid (and pageCacheWritable for a store), matched t0's
// page and t0 was aligned to the access's bytes. Only stubPageCache
// fills a cache, with a TLB entry's page and its page address (and Go
// empties them as it empties TLB entries): it holds what a TLB entry
// held. Where the processor
// speculates past a mispredicted check, the page is one a cache held: a
// page of the guest's memory, or 0.
func (v *verifier) pageCacheStep(i int, r regs, all func(regs) []edge) ([]edge, bool, error) {
	w := v.words[i]
	slot := func() (int, bool) { // an LDP of t3, t1 at [x25, #off]: the cache
		if w&0xffc07fff != 0xa9400000|uint32(t1)<<10|uint32(regS)<<5|uint32(t3) {
			return 0, false
		}
		off := int(sext(uint64(bits(w, 21, 15)), 7)) * 8
		s := (off - pageCacheOffset) / 16
		if off < pageCacheOffset || (off-pageCacheOffset)%16 != 0 || s >= len(pageCacheSlots) {
			return 0, false
		}
		return s, true
	}
	x0, x3 := r.get(uint32(t0)), r.get(uint32(t3))
	if s, ok := slot(); ok {
		r.set(uint32(t3), value{k: kPCTag, ver: -1, last: -1, cval: uint64(s)})
		r.set(uint32(t1), value{k: kPCPage, ver: -1, last: -1, cval: uint64(s)})
		return all(r), true, nil
	}
	switch {
	case wPCKey[w] != 0 && x0.k == kGuest && x0.ver >= 0:
		r.set(uint32(t2), value{k: kGuest, ver: x0.ver, last: -1, woff: int16(markKey | wPCKey[w])})
	case w == wPCCompare && x3.k == kPCTag:
		k := r.get(uint32(t2))
		if k.k != kGuest || k.woff&markKey == 0 || k.ver < 0 {
			return nil, true, v.fail(i, "a page cache compared with no access's address")
		}
		r.set(uint32(t3), value{k: kPCCompare, ver: k.ver, last: -1, cval: x3.cval, woff: k.woff &^ markKey})
	case wPCMask[w] != [2]uint64{} && x3.k == kPCCompare:
		m := wPCMask[w]
		if uint64(x3.woff) != m[0] {
			return nil, true, v.fail(i, "a page cache's check of other flags than its key's")
		}
		x3.k, x3.last = kPCMasked, int32(m[1]-1)
		r.set(uint32(t3), x3)
	default:
		return nil, false, nil
	}
	return all(r), true, nil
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
