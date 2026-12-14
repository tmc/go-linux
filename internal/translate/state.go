package translate

// The memory translated code runs on, and the registers it keeps it in.
//
// Host registers while translated code runs:
//
//	x0-x15, x19-x23, x30  the guest registers of the same numbers
//	x25 (regS)            the state: S below
//	x26 (regBudget)       instructions left; translated code returns
//	                      when it would go negative
//	x16, x17, x24, x27    scratch (t0-t3)
//	x18, x28, x29, sp     never touched (the platform register, Go's g,
//	                      the frame pointer and the goroutine's stack)
//
// The other guest registers (x16-x18, x24-x29 and sp) live in the state.
// The guest's NZCV is the host's.
//
// The state, at S:
//
//	S-512 + 16*s  page cache s (pageCacheSlot): {the address of a guest
//	              page, with pageCacheValid and pageCacheWritable; the
//	              host address of that page}, for the loads and stores
//	              through one base register; 0 when empty
//	S-256 + 8*g   guest register g (0-30; 31 is sp)
//	S + 8*k       the fields of misc (miscTPIDR, ...)
//	S + 256       the TLB: tlbSets sets of two ways (the second looked at
//	              when the first misses), each {read tag, read page, write
//	              tag, write page}, indexed by tlbIndex of the virtual
//	              page number of an access's first byte, tagged with that
//	              of its last byte (so that an access across two pages
//	              misses); page is the page's host address (0 in an
//	              emptied entry). A set is 64 bytes: one cache line
//	jumpOffset    the jump cache: jumpEntries entries of {tag, host address
//	              of a translation}, indexed by jumpIndex of the guest
//	              pc, two ways a set (index and index ^ jumpWay); the tag
//	              is pc XOR the epoch (miscEpoch), so that a new epoch
//	              empties the cache at once
//	linksOffset   the link slots: maxLinks of {the address a link goes to,
//	              its pc}, a link's slot read as [x25, x17, LSL #3] with
//	              x17 = linkIndex(slot)
//	linkedOffset  the addresses of the slots the unlinked stub linked
//	              since Go took its notes (miscLinked), linkedRing of them
//
// The guest's V registers stay in struct kw_regs, at the host address
// miscVRegs; translated code keeps them in the host's V0-V31.

const (
	regS      reg = 25
	regBudget reg = 26
	t0        reg = 16
	t1        reg = 17
	t2        reg = 24
	t3        reg = 27
)

// home is the host register of each guest register (0-30, and 31 for
// sp), or noHome for those that live in the state.
var home = func() (h [32]reg) {
	for g := range h {
		switch {
		case g <= 15, g >= 19 && g <= 23, g == 30:
			h[g] = reg(g)
		default:
			h[g] = noHome
		}
	}
	return h
}()

const noHome reg = 0xff

const guestSP = 31 // index of sp among the guest registers

// slot is the offset from S of guest register g's place in the state.
func slot(g uint32) int64 { return -256 + 8*int64(g) }

// Fields at S + 8*k.
const (
	miscTPIDR    = iota // TPIDR_EL0
	miscIRQ             // host address of the interrupt word
	miscReason          // why translated code returned (exit*)
	miscPC              // the guest pc it returned at
	miscNZCV            // the guest NZCV when it returned
	miscHostLR          // the return address into enter
	miscZero            // a zero word: the interrupt word when there is none
	miscEpoch           // the jump cache's epoch, in bits 48-63
	miscVRegs           // host address of struct kw_regs's V registers
	miscLinkSlot        // the unlinked stub's slot
	miscLinked          // the slots the unlinked stub linked since Go took its notes (state.linked; CPU.drainLinked), linkedRing if more
	miscHostFPCR        // the host's FPCR and FPSR while translated code runs
	miscHostFPSR
	miscFPState  // 1: the guest's FPCR and FPSR are in the host's (stubFPLoad)
	miscResvAddr // the exclusive monitor (opExclusive): its address, ^0 when closed
	miscResvSize // and its bytes
	miscPCReturn // stubPageCache: where to go on (x17 as it was called)
	miscPCSlot   // and the page cache it fills
	miscCount    = 32
)

const (
	tlbOffset    = 256
	tlbBits      = 10
	tlbSets      = 1 << tlbBits
	jumpOffset   = tlbOffset + tlbSets*64
	jumpBits     = 14
	jumpEntries  = 1 << jumpBits
	linksOffset  = jumpOffset + jumpEntries*16 // the link slots
	maxLinks     = 1 << 17
	linkedOffset = linksOffset + maxLinks*16 // the slots linked since Go took its notes
	linkedBits   = 12
	linkedRing   = 1 << linkedBits
)

// Why translated code returned, and what miscPC holds then.
const (
	exitBudget  = 1 // a block does not fit the budget: its host address
	exitIRQ     = 2 // the interrupt word is set: the next guest pc
	exitLookup  = 3 // the jump cache has no translation: the guest pc
	exitSyscall = 4 // an SVC retired: the guest pc past it
	exitMiss    = 5 // a load or store missed the TLB: its access's host address
	exitLoopIRQ = 6 // the interrupt word is set at a block's loop back: the block's host address
	exitStep    = 7 // Go runs an instruction (CPU.step), an exclusive one translated code leaves out: the host address of its site
)

// state is the memory of the layout above. Translated code holds its
// address in x25, so it lives as long as the CPU that owns it.
type state struct {
	pcache [16][2]uint64
	regs   [32]uint64
	misc   [miscCount]uint64
	tlb    [tlbSets][2][4]uint64
	jump   [jumpEntries][2]uint64
	// links are the link slots (translate.go, linkRef): zero pages until
	// slots take them, so that only the slots in use cost memory.
	links [maxLinks][2]uint64
	// linked are the addresses of the slots the unlinked stub linked
	// since Go took its notes, the first linkedRing of them (miscLinked).
	linked [linkedRing]uint64
}

const invalidTag = ^uint64(0)

// tlbIndex is the TLB set of a virtual page number: its low bits. A
// hash of more bits would part pages that share them (a stack and the
// mappings below it, both growing down from aligned tops), but costs an
// instruction on the path from an address to its access, which code
// that follows pointers waits for; the second way takes such pairs.
func tlbIndex(vpn uint64) uint64 { return vpn & (tlbSets - 1) }

// tlbIndexCode emits x17 = the TLB index of x16's page.
func (a *asm) tlbIndexCode() { a.ubfx(t1, t0, 12, tlbBits) }

// The page caches: a load or store through base register g, of a
// power of two bytes at an address aligned to them, takes the page of
// page cache pageCacheSlot[g] (-1: none) when its address is in that
// page, and else checks the TLB and puts the page there. The registers
// that keep their values across calls (x19-x28), the frame pointer and
// sp hold the long-lived pointers a program accesses its data through:
// an access through them finds the page of the one before nearly always.
// The caches hold copies of TLB entries: emptied (clearPageCaches) where
// an entry is (a mapping or a permission gone), not where one is evicted
// (the page stays mapped).
var pageCacheSlot = func() (s [32]int8) {
	for g := range s {
		s[g] = -1
	}
	for k, g := range pageCacheSlots {
		s[g] = int8(k)
	}
	return s
}()

// pageCacheSlots are the base registers with a page cache, in order.
var pageCacheSlots = []int{19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 31}

const (
	pageCacheOffset   = -512  // S + pageCacheOffset: page cache 0
	pageCacheValid    = 0x800 // in a page cache's page address
	pageCacheWritable = 0x400 // and the page may be written
)

// clearPageCaches empties the page caches: their page addresses lack
// pageCacheValid, so that no address finds them, and their host pages
// are 0, as an emptied TLB entry's are.
func (s *state) clearPageCaches() {
	for i := range s.pcache {
		s.pcache[i] = [2]uint64{}
	}
}

func (s *state) clearTLB() {
	for i := range s.tlb {
		s.clearSet(uint16(i))
	}
}

// clearSet empties set i: the tags match no page, and the pages are 0,
// so that an access a mispredicted tag check lets the processor start
// reads nothing (tlbCheck).
func (s *state) clearSet(i uint16) {
	for w := range s.tlb[i] {
		s.tlb[i][w] = [4]uint64{invalidTag, 0, invalidTag, 0}
	}
}

// newEpoch empties the jump cache: entries of an older epoch never
// match. After 2^16 epochs the tags would come round: clear it then.
func (s *state) newEpoch() {
	s.misc[miscEpoch] += 1 << 48
	if s.misc[miscEpoch] == 0 {
		s.clearJump()
	}
}

func (s *state) clearJump() {
	for i := range s.jump {
		s.jump[i][0] = invalidTag
	}
}

// current says whether a jump cache tag is of the current epoch (its
// bits 48-63; a pc in the jump cache is word-aligned and below 2^48,
// and dispatch looks no other up there, so that no tag is invalidTag).
func (s *state) current(tag uint64) bool {
	return tag != invalidTag && tag>>48 == s.misc[miscEpoch]>>48
}

// jumpTag is the tag of pc's entry in the current epoch.
func (s *state) jumpTag(pc uint64) uint64 { return pc ^ s.misc[miscEpoch] }

// jumpIndex is the first way of pc's set: the instruction number
// (pc >> 2) folded with the bits above the index, so that code at the
// same offset of different 256 KiB stretches does not share a set.
func jumpIndex(pc uint64) uint64 { return (pc ^ pc>>jumpFold) >> 2 & (jumpEntries - 1) }

const (
	jumpFold   = jumpBits
	jumpWayBit = jumpBits - 1
	jumpWay    = 1 << jumpWayBit
)

// linkIndex is the index of link slot slot as a link's LDR takes it:
// the slot's address is x25 + 8*linkIndex.
func linkIndex(slot uint32) uint32 { return 2 * (linksOffset/16 + slot) }
