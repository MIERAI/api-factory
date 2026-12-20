package verify

import (
	"crypto/aes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/MIERAI/api-factory/runtime/secret"
)

// SUN: 每碰一次生成新签名的 NFC 标签(NTAG 424 DNA 的 SUN,明文的 UID 和计数器 + CMAC;NXP AN12196)。
//
//	https://主机<Path>字段1.字段2?uid=<UID 14 个十六进制>&ctr=<计数器 6 个十六进制,低字节在前>&cmac=<16 个十六进制>
//	会话密钥 = AES-CMAC(标签的密钥, 3C C3 00 01 00 80 ‖ UID ‖ 计数器(低字节在前))
//	cmac     = AES-CMAC(会话密钥, 「字段1.字段2?uid=…&ctr=…&cmac=」这段 ASCII) 的第 1、3、5 … 15 字节
//	标签的密钥 = TagKey(主密钥, UID)
//
// 十六进制只认大写。计数器防重放: Result.CounterOps(同一个事务里,计数器只增不减)。
type SUN struct {
	Label string // 设计稿里方式的名字(也是计数器的表里的 method)
	Key   string // 主密钥的密钥环的名字(secret.Ring)
	Path  string // 路径的前缀(例 /t/)
}

func (s SUN) Name() string { return s.Label }

var sunQuery = regexp.MustCompile(`^uid=([0-9A-F]{14})&ctr=([0-9A-F]{6})&cmac=([0-9A-F]{16})$`)

func (s SUN) Match(raw string) (string, bool) {
	path, bare, ok := shape(raw)
	if !ok || bare || strings.Contains(path, "#") || !strings.Contains(path, "?") {
		return "", false
	}
	body, ok := strings.CutPrefix(path, s.Path)
	if !ok || strings.Contains(body, "/") {
		return "", false
	}
	return body, true
}

func (s SUN) Verify(body string, fields []Field) (Result, error) {
	head, query, _ := strings.Cut(body, "?")
	m := sunQuery.FindStringSubmatch(query)
	if m == nil {
		return Result{}, ErrInvalid
	}
	vals, ok := fieldValues(strings.Split(head, "."), fields)
	if !ok {
		return Result{}, ErrInvalid
	}
	uid, _ := hex.DecodeString(m[1])
	ctr, _ := hex.DecodeString(m[2])
	mac, _ := hex.DecodeString(m[3])
	input := body[:len(body)-len(m[3])] // 从 字段1 到 "cmac=" 为止
	ring, err := secret.Ring(s.Key)
	if err != nil {
		return Result{}, ErrInvalid
	}
	okAny := false
	for _, master := range ring {
		if hmac.Equal(mac, SUNMAC(TagKey(master, m[1]), uid, ctr, []byte(input))) {
			okAny = true
		}
	}
	if !okAny {
		return Result{}, ErrInvalid
	}
	n := int64(ctr[0]) | int64(ctr[1])<<8 | int64(ctr[2])<<16
	return Result{Fields: vals, HasCounter: true, Tag: m[1], Counter: n}, nil
}

// TagKey: 标签的密钥 = HMAC-SHA256(主密钥, "api-factory sun|" + UID 的十六进制(大写)) 的前 16 字节。写标签的工具用同一个函数。
func TagKey(master []byte, uidHex string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte("api-factory sun|" + strings.ToUpper(uidHex)))
	return m.Sum(nil)[:16]
}

// SUNMAC: AN12196 的 SDMMAC: 会话密钥 = CMAC(k, SV2),MAC = CMAC(会话密钥, input) 的奇数下标的 8 个字节。
// ctr = 计数器的 3 个字节(低字节在前,和 URL 里的顺序一样)。
func SUNMAC(k, uid, ctr, input []byte) []byte {
	sv2 := append([]byte{0x3c, 0xc3, 0x00, 0x01, 0x00, 0x80}, uid...)
	sv2 = append(sv2, ctr...)
	full := cmac(cmac(k, sv2), input)
	out := make([]byte, 8)
	for i := range out {
		out[i] = full[2*i+1]
	}
	return out
}

// IssueSUN: 标签会镜像出来的 URL 的路径部分(<Path>字段?uid=…&ctr=…&cmac=…;写标签的工具、测试用)。
func (s SUN) Issue(master []byte, uidHex string, counter uint32, fields ...string) string {
	uidHex = strings.ToUpper(uidHex)
	uid, _ := hex.DecodeString(uidHex)
	ctr := []byte{byte(counter), byte(counter >> 8), byte(counter >> 16)}
	pre := strings.Join(fields, ".") + fmt.Sprintf("?uid=%s&ctr=%s&cmac=", uidHex, strings.ToUpper(hex.EncodeToString(ctr)))
	mac := SUNMAC(TagKey(master, uidHex), uid, ctr, []byte(pre))
	return s.Path + pre + strings.ToUpper(hex.EncodeToString(mac))
}

// cmac: AES-CMAC(RFC 4493)。
func cmac(k, m []byte) []byte {
	bl, err := aes.NewCipher(k)
	if err != nil {
		panic(err) // k 总是 16 字节
	}
	l := make([]byte, 16)
	bl.Encrypt(l, l)
	k1 := dbl(l)
	k2 := dbl(k1)
	n := (len(m) + 15) / 16
	complete := n > 0 && len(m)%16 == 0
	if n == 0 {
		n = 1
	}
	last := make([]byte, 16)
	if complete {
		copy(last, m[(n-1)*16:])
		xor(last, k1)
	} else {
		r := m[(n-1)*16:]
		copy(last, r)
		last[len(r)] = 0x80
		xor(last, k2)
	}
	x := make([]byte, 16)
	for i := 0; i < n-1; i++ {
		xor(x, m[i*16:(i+1)*16])
		bl.Encrypt(x, x)
	}
	xor(x, last)
	bl.Encrypt(x, x)
	return x
}

func dbl(b []byte) []byte {
	o := make([]byte, 16)
	var c byte
	for i := 15; i >= 0; i-- {
		o[i] = b[i]<<1 | c
		c = b[i] >> 7
	}
	if b[0]&0x80 != 0 {
		o[15] ^= 0x87
	}
	return o
}

func xor(a, b []byte) {
	for i := range a {
		a[i] ^= b[i]
	}
}
