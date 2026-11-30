# LuRand
Unique random numbers at any scale, for Go, with no dependencies.

LuRand hands out every number in `[0, Max)` exactly once, in an unpredictable order. Each call takes `O(1)` time, and the generator uses 128 bytes whether `Max` is a thousand or 2^62. It does not keep a list of the numbers already used. It is safe for concurrent use, survives restarts, and can be split across instances without any coordination.

## What it is for
- **Coupon, invite and redeem codes.** Issue codes that never collide, then check one with `Issued` without storing the codes you issued. Read [Keeping codes unguessable](#keeping-codes-unguessable) first.
- **Public IDs that do not leak your volume.** Turn an auto-increment ID into an opaque one with `Permutation.At(id)`, and turn it back with `Index`. Order number 1001 no longer tells anyone you had 1000 orders.
- **Random draws and assignments without replacement.** Run a lottery over millions of tickets. Or spread users evenly over groups: `Max` = number of groups, `K` = group size, and every group gets exactly `K` users in random order.
- **Randomized traversal of a huge space.** Visit every IP address, ID or shard key exactly once in random order, for sampling, crawling or spreading load, and pause and resume at any point.

## Install
```bash
go get github.com/yihaoye/lurand
```

## Quick start
```go
key, _ := lurand.GenerateKey() // once: store it as a secret and reuse it

g, err := lurand.NewPRP(lurand.PRPConfig{
    Max: 1_000_000_000_000, // numbers come from [0, 10^12)
    Key: key,
})
num, err := g.Next() // err == lurand.ErrExhausted after the last number
```

The same `Max`, `K` and `Key` always produce the same sequence. To hand out every number `K` times instead of once, set `K`.

## Restarts and multiple instances
The sequence is fixed by the config, so a generator's only state is how far it has got (`Position()`). As long as no position is used twice, no number repeats.

**One process, across restarts.** Set `Reserve`: before handing out numbers, the generator asks you to save a position it will not go past. Save it durably. On start, resume from the saved value. A crash skips at most the unused rest of one block and never repeats a number.
```go
cfg := lurand.PRPConfig{
    Max: 1_000_000_000_000, Key: key,
    ReserveSize: 1000, // one write per 1000 numbers
    Reserve: func(end uint64) error { return store.Save("coupon-seq", end) },
}
g, err := lurand.NewPRPAt(cfg, store.Load("coupon-seq")) // 0 on first start
```

**A fixed set of instances.** Give each instance its own shard. Shards split the sequence between them and never overlap, with no shared state. Each shard can use `Reserve` and resume with `NewPRPShardAt`. The number of shards must not change while the sequence is in use, and each shard must run on only one instance at a time.
```go
g, err := lurand.NewPRPShard(cfg, podOrdinal, 3) // the same cfg and shard count everywhere
```
With `Reserve`, every shard needs its own saved position. The callback only receives `end`, so capture the shard number in the closure:
```go
key := fmt.Sprintf("coupon-seq-%d", podOrdinal)
cfg.Reserve = func(end uint64) error { return store.Save(key, end) }
g, err := lurand.NewPRPShardAt(cfg, podOrdinal, 3, store.Load(key))
```

**A changing set of instances.** Hand out blocks of positions from an atomic counter you already have, such as a database sequence, Redis `INCRBY` or etcd. Then compute numbers with `Permutation.At(pos) / K`.

## Keeping codes unguessable
Unique is not the same as hard to guess. If `Max` is 10^6 and you have issued 10^5 codes, a random guess hits a valid code 1 time in 10. The chance that a guess is valid is `issued / Max`. So:
- Make `Max` much larger than the number of codes you will ever issue. At 10^6 times larger, a guess works one time in a million. `Max` costs nothing, because memory does not depend on it.
- Keep the key secret. Anyone with the key can compute every code.
- Still rate-limit redemption attempts.

To turn numbers into short codes, encode them in a fixed width, for example base 32 or base 36 padded to the length of `Max - 1`.

## When not to use it
- **Small ranges where unpredictability matters (below about 10^6).** The order is still a correct permutation, but it is easier to tell apart from random. Shuffle in memory with `crypto/rand` instead; memory is small at that size anyway.
- **When `Max` has to grow later.** A different `Max` gives a different sequence. Pick a `Max` that is large enough for the lifetime of the data.
- **When you need certified format-preserving encryption, for example for card numbers.** Use an audited FF1 implementation.

## How it works
Number `i` is `Permutation.At(i)`. `At` is a keyed pseudo-random permutation of `[0, Max)`: a 10-round Feistel network with SipHash-2-4, kept inside the range by cycle-walking. Because it is a permutation, different positions always give different numbers, so the generator only needs a counter. The design, the security limits and the benchmarks are in [DESIGN.md](DESIGN.md).

## License
[MIT](LICENSE)
