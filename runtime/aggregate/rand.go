package aggregate

// Rand 是 PCG32(PCG-XSH-RR,64 位状态、32 位输出;O'Neill 2014)。只用整数运算:
// 同一个种子在 amd64、arm64、WebAssembly 上得到同一串数。不是密码学安全的,只用于游戏和业务规则。
type Rand struct {
	state uint64
	inc   uint64
}

// defaultStream 是 NewRand 使用的序列号(任意的奇数常量;改了它所有存下来的种子的结果都会变,不能改)。
const defaultStream = 0xda3e39cb94b95bdb

// NewRand 用种子建一个生成器(序列固定)。
func NewRand(seed uint64) *Rand { return NewRandStream(seed, defaultStream) }

// NewRandStream 和 PCG 参考实现的 pcg32_srandom(initstate, initseq) 相同:同一个种子、不同的序列 = 互相独立的数列。
func NewRandStream(seed, stream uint64) *Rand {
	r := &Rand{inc: stream<<1 | 1}
	r.Uint32()
	r.state += seed
	r.Uint32()
	return r
}

// Uint32 返回下一个 32 位的数。
func (r *Rand) Uint32() uint32 {
	old := r.state
	r.state = old*6364136223846793005 + r.inc
	xorshifted := uint32(((old >> 18) ^ old) >> 27)
	rot := uint32(old >> 59)
	return xorshifted>>rot | xorshifted<<((-rot)&31)
}

// Uint64 返回下一个 64 位的数(两个 Uint32 拼起来)。
func (r *Rand) Uint64() uint64 { return uint64(r.Uint32())<<32 | uint64(r.Uint32()) }

// IntN 返回 [0, n) 里均匀分布的整数(拒绝采样,没有偏差)。n <= 0 时 panic。
func (r *Rand) IntN(n int) int {
	if n <= 0 {
		panic("aggregate: IntN 的 n 必须大于 0")
	}
	if uint64(n) <= 0xffffffff {
		bound := uint32(n)
		threshold := -bound % bound // = (2^32 - bound) % bound
		for {
			if x := r.Uint32(); x >= threshold {
				return int(x % bound)
			}
		}
	}
	bound := uint64(n)
	threshold := -bound % bound
	for {
		if x := r.Uint64(); x >= threshold {
			return int(x % bound)
		}
	}
}

// Range 返回 [lo, hi] 里的整数(包含两端)。
func (r *Rand) Range(lo, hi int) int {
	if hi < lo {
		panic("aggregate: Range 的 hi 小于 lo")
	}
	return lo + r.IntN(hi-lo+1)
}

// Chance 以 num/den 的概率返回 true(例: Chance(3, 100) = 3%)。num <= 0 永远 false,num >= den 永远 true;都会消耗一个随机数,
// 让「概率改成 0 或 100%」不改变后面的数列。
func (r *Rand) Chance(num, den int) bool {
	if den <= 0 {
		panic("aggregate: Chance 的 den 必须大于 0")
	}
	return r.IntN(den) < num
}

// Weighted 按权重返回下标(权重是非负整数,至少一个大于 0)。
func (r *Rand) Weighted(weights []int) int {
	total := 0
	for _, w := range weights {
		if w < 0 {
			panic("aggregate: Weighted 的权重不能是负数")
		}
		total += w
	}
	if total <= 0 {
		panic("aggregate: Weighted 的权重总和必须大于 0")
	}
	x := r.IntN(total)
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	panic("unreachable")
}

// Shuffle 打乱 n 个元素的顺序(Fisher–Yates),swap 交换下标 i 和 j。
func (r *Rand) Shuffle(n int, swap func(i, j int)) {
	for i := n - 1; i > 0; i-- {
		swap(i, r.IntN(i+1))
	}
}
