package lurand

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/bits"
	"sync"
	"sync/atomic"
)

const (
	// MaxPermutationSize is the largest domain a Permutation supports (2^62).
	MaxPermutationSize = 1 << 62

	// MinKeySize is the minimum secret length accepted by NewPermutation.
	MinKeySize = 16

	// prpRounds is the number of Feistel rounds. Luby–Rackoff needs 4 for a strong PRP
	// with an ideal round function; 10 matches NIST FF1 and leaves a security margin.
	prpRounds = 10
)

// Compile-time check that prpRounds is even: the alternating half widths only return to
// (u, v) after an even number of rounds, otherwise encrypt would not be a permutation of [0, 2^b).
var _ = [1]struct{}{}[prpRounds%2]

// ErrExhausted is returned once every number of the domain has been handed out.
var ErrExhausted = errors.New("lurand: no more numbers available")

// Permutation is a keyed pseudo-random permutation (PRP) over [0, n).
//
// It is a 10-round alternating Feistel network on b = ceil(log2 n) bits with SipHash-2-4
// as round function, restricted to [0, n) by cycle-walking (Black & Rogaway, 2002):
// if the output falls outside [0, n), it is encrypted again until it lands inside.
// Because a Feistel network is a bijection for any round function, and cycle-walking
// a bijection keeps it one, At is a bijection on [0, n) for every key.
//
// Without the key, the order is computationally indistinguishable from a random
// permutation, as long as n is not tiny (see README: below about 10^6 the Feistel
// security bound gets weak and an in-memory shuffle is the better choice).
//
// A Permutation holds no state besides its key: O(1) space for any n. It is safe for
// concurrent use.
type Permutation struct {
	n      uint64
	u, v   uint   // bit widths of the two Feistel halves, u = b/2, v = b-u
	k0, k1 uint64 // SipHash key derived from the secret
}

// NewPermutation creates the permutation of [0, n) selected by key. The same (n, key)
// always yields the same permutation. key must be at least MinKeySize bytes of secret,
// high-entropy data, e.g. from GenerateKey.
func NewPermutation(n uint64, key []byte) (*Permutation, error) {
	if n == 0 || n > MaxPermutationSize {
		return nil, errors.New("lurand: permutation size must be in [1, 2^62]")
	}
	if len(key) < MinKeySize {
		return nil, errors.New("lurand: key must be at least 16 bytes")
	}
	sum := sha256.Sum256(key)
	b := uint(bits.Len64(n - 1)) // smallest b with 2^b >= n, so 2^b < 2n: cycle-walking takes < 2 steps on average
	return &Permutation{
		n:  n,
		u:  b / 2,
		v:  b - b/2,
		k0: binary.LittleEndian.Uint64(sum[:8]),
		k1: binary.LittleEndian.Uint64(sum[8:16]),
	}, nil
}

// GenerateKey returns a random 32-byte key from crypto/rand.
func GenerateKey() ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}

// Size returns n, the size of the domain [0, n).
func (p *Permutation) Size() uint64 { return p.n }

// At returns the element at position i of the permutation. It panics if i >= n.
func (p *Permutation) At(i uint64) uint64 {
	if i >= p.n {
		panic("lurand: permutation index out of range")
	}
	x := p.encrypt(i)
	for x >= p.n {
		x = p.encrypt(x)
	}
	return x
}

// Index is the inverse of At: it returns the position i such that At(i) == x.
// It panics if x >= n.
//
// Index works on permutation positions. A PRP with K > 1 or a shard maps positions to
// numbers differently; use PRP.Issued to ask whether a number was handed out.
func (p *Permutation) Index(x uint64) uint64 {
	if x >= p.n {
		panic("lurand: permutation value out of range")
	}
	i := p.decrypt(x)
	for i >= p.n {
		i = p.decrypt(i)
	}
	return i
}

// roundFunc is the Feistel round function F(round, half). The domain size is mixed in
// so that the same key gives unrelated permutations for different n.
func (p *Permutation) roundFunc(round int, half uint64) uint64 {
	return sipHash24(p.k0, p.k1, p.n, half|uint64(round)<<56)
}

// width returns the bit width of the half that is replaced in the given round.
// Halves alternate between u and v bits (as in NIST FF1), which lets b be odd.
func (p *Permutation) width(round int) uint {
	if round%2 == 0 {
		return p.u
	}
	return p.v
}

// encrypt applies the Feistel network on [0, 2^b). State (a, c) starts with a = high u bits
// and c = low v bits; each round: a, c = c, (a XOR F(c)) mod 2^width. After an even number
// of rounds the widths are back to (u, v).
func (p *Permutation) encrypt(x uint64) uint64 {
	a, c := x>>p.v, x&mask(p.v)
	for r := 0; r < prpRounds; r++ {
		a, c = c, (a^p.roundFunc(r, c))&mask(p.width(r))
	}
	return a<<p.v | c
}

// decrypt undoes encrypt round by round: given (a', c') = (c, (a XOR F(c)) mod 2^w),
// recover c = a' and a = (c' XOR F(a')) mod 2^w.
func (p *Permutation) decrypt(y uint64) uint64 {
	a, c := y>>p.v, y&mask(p.v)
	for r := prpRounds - 1; r >= 0; r-- {
		a, c = (c^p.roundFunc(r, a))&mask(p.width(r)), a
	}
	return a<<p.v | c
}

func mask(w uint) uint64 { return 1<<w - 1 }

// PRPConfig configures a PRP generator.
type PRPConfig struct {
	// Max: numbers are drawn from [0, Max).
	Max uint64
	// K: each number is returned exactly K times (0 means 1). Max*K must not exceed MaxPermutationSize.
	K uint64
	// Key: secret selecting the order, at least MinKeySize bytes. Keep it stable for the lifetime
	// of the sequence and keep it secret: whoever has it can compute every number.
	Key []byte

	// Reserve, if set, makes restarts safe without saving the position after every number.
	// Before handing out position p (as counted by Position), the generator makes sure a call
	// Reserve(end) with end > p has returned nil, reserving ReserveSize positions at a time.
	// Reserve must durably save end; after a restart, resume with NewPRPAt(cfg, end)
	// (NewPRPShardAt for a shard). Positions reserved but not handed out before a crash are
	// skipped, never repeated. Calls are serialized and end only grows. If Reserve fails,
	// Next returns its error and the position it was about to use is skipped.
	Reserve func(end uint64) error
	// ReserveSize is how many positions one Reserve call covers (0 means 1000).
	ReserveSize uint64
}

func (c PRPConfig) build() (perm *Permutation, k, total uint64, err error) {
	k = c.K
	if k == 0 {
		k = 1
	}
	if c.Max == 0 {
		return nil, 0, 0, errors.New("lurand: Max must be > 0")
	}
	hi, total := bits.Mul64(c.Max, k)
	if hi != 0 || total > MaxPermutationSize {
		return nil, 0, 0, errors.New("lurand: Max*K exceeds 2^62")
	}
	perm, err = NewPermutation(total, c.Key)
	return perm, k, total, err
}

// PRP generates unique random numbers in [0, Max) (each exactly K times) in O(1) time
// and O(1) space, independent of Max. Its only state is a counter: the i-th call returns
// Permutation.At(offset + i*stride) / K, where offset = 0 and stride = 1 unless the
// generator is a shard (see NewPRPShard). It is safe for concurrent use.
type PRP struct {
	next   atomic.Uint64 // positions taken so far (may run past count; Position clamps it)
	perm   *Permutation
	k      uint64
	offset uint64 // first sequence position of this generator
	stride uint64 // distance between consecutive positions of this generator
	count  uint64 // number of positions this generator owns

	reserve     func(end uint64) error
	reserveSize uint64
	reserved    atomic.Uint64 // positions below this may be handed out (only used with reserve)
	reserveMu   sync.Mutex
}

// NewPRP creates a generator starting at position 0.
func NewPRP(cfg PRPConfig) (*PRP, error) {
	return NewPRPAt(cfg, 0)
}

// NewPRPAt creates a generator that resumes at position pos (e.g. a value saved from
// Position before a restart). With the same cfg it continues the same sequence.
func NewPRPAt(cfg PRPConfig, pos uint64) (*PRP, error) {
	return NewPRPShardAt(cfg, 0, 1, pos)
}

// NewPRPShard creates shard number shard of shards generators that together hand out
// the whole sequence of cfg exactly once, with no coordination between them: shard j
// uses sequence positions j, j+shards, j+2*shards, ... Run one shard per instance
// (e.g. shard = pod ordinal) with the same cfg and shards on every instance.
//
// shards must not change while the sequence is in use, and each shard must run at
// most once at a time; otherwise positions overlap and numbers repeat.
func NewPRPShard(cfg PRPConfig, shard, shards uint64) (*PRP, error) {
	return NewPRPShardAt(cfg, shard, shards, 0)
}

// NewPRPShardAt is NewPRPShard resuming at pos, a value saved from that shard's Position.
func NewPRPShardAt(cfg PRPConfig, shard, shards, pos uint64) (*PRP, error) {
	perm, k, total, err := cfg.build()
	if err != nil {
		return nil, err
	}
	if shards == 0 || shards > total {
		return nil, errors.New("lurand: shards must be in [1, Max*K]")
	}
	if shard >= shards {
		return nil, errors.New("lurand: shard must be < shards")
	}
	count := (total - shard + shards - 1) / shards // positions p < total with p % shards == shard
	if pos > count {
		return nil, errors.New("lurand: position out of range")
	}
	g := &PRP{perm: perm, k: k, offset: shard, stride: shards, count: count,
		reserve: cfg.Reserve, reserveSize: cfg.ReserveSize}
	if g.reserveSize == 0 {
		g.reserveSize = 1000
	}
	g.next.Store(pos)
	g.reserved.Store(pos)
	return g, nil
}

// Next returns the next number, or ErrExhausted once all values of this generator
// (all Max*K values, or the shard's share of them) have been returned.
func (g *PRP) Next() (uint64, error) {
	i := g.next.Add(1) - 1
	if i >= g.count {
		g.next.Store(g.count) // keep the counter from creeping towards overflow
		return 0, ErrExhausted
	}
	if g.reserve != nil && i >= g.reserved.Load() {
		if err := g.reserveThrough(i); err != nil {
			return 0, err
		}
	}
	return g.perm.At(g.offset+i*g.stride) / g.k, nil
}

// reserveThrough calls Reserve until position i is covered.
func (g *PRP) reserveThrough(i uint64) error {
	g.reserveMu.Lock()
	defer g.reserveMu.Unlock()
	for r := g.reserved.Load(); i >= r; r = g.reserved.Load() {
		end := g.count
		if g.count-r > g.reserveSize {
			end = r + g.reserveSize
		}
		if err := g.reserve(end); err != nil {
			return err
		}
		g.reserved.Store(end)
	}
	return nil
}

// Position returns how many positions this generator has used up: values handed out,
// plus positions skipped (a failed Reserve, or a resume from a reservation end) and
// positions taken by Next calls still in flight. Persist it to resume with NewPRPAt
// (or NewPRPShardAt for a shard).
func (g *PRP) Position() uint64 {
	if pos := g.next.Load(); pos < g.count {
		return pos
	}
	return g.count
}

// Remaining returns how many values this generator can still hand out.
func (g *PRP) Remaining() uint64 { return g.count - g.Position() }

// Issued returns how many copies of x lie at positions this generator has used up
// (see Position): 0 or 1 when K = 1, up to K otherwise. That is "handed out or skipped":
// a copy whose position was skipped counts too, although nobody received it. Without
// storing state there is no way to tell the two apart, so do not use Issued to count
// what was actually delivered.
//
// It returns 0 for x >= Max, so it can be fed untrusted input, e.g. to reject coupon
// codes that were never issued without storing the issued codes; a skipped code is
// accepted, but it can only be guessed, like any other. A shard only counts its own
// positions. Time O(K).
func (g *PRP) Issued(x uint64) uint64 {
	if x >= g.perm.n/g.k {
		return 0
	}
	taken := g.Position()
	var n uint64
	for r := uint64(0); r < g.k; r++ {
		p := g.perm.Index(x*g.k + r) // sequence position that yields this copy of x
		if p%g.stride == g.offset && (p-g.offset)/g.stride < taken {
			n++
		}
	}
	return n
}
