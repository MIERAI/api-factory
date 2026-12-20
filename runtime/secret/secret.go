// Package secret: 组合命令里的随机码和摘要(docs/design/g2-random-digest.md)。
//
//   - Code: 随机码(Crockford base32 大写,去掉 I L O U)。生产 = crypto/rand;测试环境(FACTORY_TEST_SEED=1)
//     请求头 X-Factory-Seed 给了种子时 = 由 (种子, 名字, 第几次) 确定(验收的参考模型算出同一个码)
//   - Digest: SHA-256 的十六进制(小写)
//   - Sign: HMAC-SHA256 的十六进制,密钥来自环境变量 NAME_FILE(文件,一行一个)或 NAME(逗号隔开);
//     值是 base64,解码后至少 MinBytes 字节;多个 = 密钥环,签名用第一个
//
// 这里的错误信息只说「哪个名字、第几个、哪里不对」,从不带密钥的值、码的原文。
package secret

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/MIERAI/api-factory/runtime/aggexec"
)

// Alphabet: Crockford base32(32 个字符: 每个字符 5 位;256 是 32 的倍数,取低 5 位没有偏差)。
const Alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// MinBytes: 密钥最短的长度(256 位)。
const MinBytes = 32

// Attempts: 生成的码撞了唯一约束时最多试几次(第 1 次 + 重来 2 次)。
const Attempts = 3

// ErrNotSet: NAME 和 NAME_FILE 都没有设置。
var ErrNotSet = errors.New("secret: not set")

// Code: 名字为 name 的随机码(n 个字符)。attempt = 第几次(0 起;撞了唯一约束重来时 + 1)。
func Code(ctx context.Context, name string, n, attempt int) (string, error) {
	if seed, ok := aggexec.SeedFrom(ctx); ok {
		return CodeFromSeed(seed, name, n, attempt), nil
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("secret: crypto/rand: %w", err)
	}
	for i := range b {
		b[i] = Alphabet[b[i]&31]
	}
	return string(b), nil
}

// CodeFromSeed: 测试的确定的码 = HMAC-SHA256(种子, "api-factory code|名字|第几次|块") 的每个字节的低 5 位。
// 验收的参考模型用它预测服务器生成的码(同一个算法,不是同一份状态)。
func CodeFromSeed(seed uint64, name string, n, attempt int) string {
	var key [8]byte
	binary.BigEndian.PutUint64(key[:], seed)
	out := make([]byte, 0, n)
	for block := 0; len(out) < n; block++ {
		m := hmac.New(sha256.New, key[:])
		m.Write([]byte("api-factory code|" + name + "|" + strconv.Itoa(attempt) + "|" + strconv.Itoa(block)))
		for _, b := range m.Sum(nil) {
			if len(out) == n {
				break
			}
			out = append(out, Alphabet[b&31])
		}
	}
	return string(out)
}

// Digest: SHA-256 的十六进制(小写)。
func Digest(v string) string {
	s := sha256.Sum256([]byte(v))
	return hex.EncodeToString(s[:])
}

// Sign: HMAC-SHA256(密钥 name 的第一个, parts 用 "|" 连起来)的十六进制(小写)。
func Sign(name string, parts ...string) (string, error) {
	ring, err := Ring(name)
	if err != nil {
		return "", err
	}
	return SignWith(ring[0], parts...), nil
}

// MustSign: Sign;密钥读不到 → panic。生成的代码用它: 用到的密钥在 init 里 Require 过,服务器启动时
// CheckRequired 已经确认读得到(读不到不启动),请求里不会走到 panic。
func MustSign(name string, parts ...string) string {
	v, err := Sign(name, parts...)
	if err != nil {
		panic(err)
	}
	return v
}

// SignWith: 给定的密钥的 HMAC-SHA256(parts 用 "|" 连起来)。
func SignWith(key []byte, parts ...string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(m.Sum(nil))
}

// TestKey: 测试环境(FACTORY_TEST_SEED=1)的密钥 = SHA-256("api-factory test key|" + 名字)。
// 公开的、由名字推出来的: 只给测试用(验收的参考模型用同一个算出期待的摘要)。
func TestKey(name string) []byte {
	s := sha256.Sum256([]byte("api-factory test key|" + name))
	return s[:]
}

var (
	mu       sync.Mutex
	rings    = map[string][][]byte{}
	required = map[string]bool{}
)

// TestPrevious: 测试环境的第二把密钥的名字的后缀(G7: 换密钥期间新旧两把都认,验收用两把各签一些码)。
const TestPrevious = "|previous"

// TestRing: 测试环境的密钥环 = [TestKey(名字), TestKey(名字 + TestPrevious)](签名用第一把;G2 的签名摘要不受影响)。
func TestRing(name string) [][]byte { return [][]byte{TestKey(name), TestKey(name + TestPrevious)} }

// Ring: 密钥环(第一个签名,全部用来校验)。测试环境 = TestRing(name),不读环境变量。
func Ring(name string) ([][]byte, error) {
	mu.Lock()
	defer mu.Unlock()
	if r, ok := rings[name]; ok {
		return r, nil
	}
	var r [][]byte
	if aggexec.TestSeedEnabled() {
		r = TestRing(name)
	} else {
		var err error
		if r, err = Load(name, os.Getenv); err != nil {
			return nil, err
		}
	}
	rings[name] = r
	return r, nil
}

// Load: 从环境变量读密钥环(NAME_FILE 优先)。getenv = nil → os.Getenv。错误信息不带值。
func Load(name string, getenv func(string) string) ([][]byte, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var raw []string
	source := name
	if path := getenv(name + "_FILE"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("secret %s_FILE: cannot read the file", name)
		}
		raw = strings.Split(string(b), "\n")
		source = name + "_FILE"
	} else if v := getenv(name); v != "" {
		raw = strings.Split(v, ",")
	} else {
		return nil, fmt.Errorf("%w: %s or %s_FILE", ErrNotSet, name, name)
	}
	var keys [][]byte
	for i, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" || strings.HasPrefix(r, "#") {
			continue
		}
		k, err := decode(r)
		if err != nil {
			return nil, fmt.Errorf("secret %s: entry %d is not base64", source, i+1)
		}
		if len(k) < MinBytes {
			return nil, fmt.Errorf("secret %s: entry %d is %d bytes, need at least %d", source, i+1, len(k), MinBytes)
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: %s has no entries", ErrNotSet, source)
	}
	return keys, nil
}

func decode(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("not base64")
}

// Require: 生成的代码在 init 里登记用到的密钥的名字(服务器启动时 CheckRequired 检查,没有就不启动)。
func Require(names ...string) {
	mu.Lock()
	defer mu.Unlock()
	for _, n := range names {
		required[n] = true
	}
}

// Required: 登记过的密钥的名字(排好序)。
func Required() []string {
	mu.Lock()
	defer mu.Unlock()
	out := make([]string, 0, len(required))
	for n := range required {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// CheckRequired: 登记过的密钥都读得到吗(错误只带名字)。
func CheckRequired() error {
	var errs []error
	for _, n := range Required() {
		if _, err := Ring(n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reset: 测试用(清掉缓存的密钥环)。
func reset() {
	mu.Lock()
	defer mu.Unlock()
	rings = map[string][][]byte{}
	required = map[string]bool{}
}
