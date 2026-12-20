package verify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strings"

	"github.com/MIERAI/api-factory/runtime/secret"
)

// Signed: 签名码(二维码、普通的 NFC 贴纸)。
//
//	码的本体 = 字段1 "." 字段2 … "." base64url(HMAC-SHA256(密钥, 域 "|" 字段1 "|" 字段2 …) 的前 SigBytes 字节)
//
// 形状: https://任意主机<Path>本体 / <Path>本体 / 本体(只有 Bare 的方式认)。不带查询、片段。
type Signed struct {
	Label    string // 设计稿里方式的名字
	Key      string // 密钥环的名字(secret.Ring)
	Domain   string // 域(签名的输入的开头)
	Path     string // 路径的前缀(例 /c/)
	SigBytes int    // 截断到几个字节(8~32)
	Bare     bool   // 只有本体的码也认(设计稿的第一个签名码)
}

func (s Signed) Name() string { return s.Label }

func (s Signed) Match(raw string) (string, bool) {
	path, bare, ok := shape(raw)
	switch {
	case !ok:
		return "", false
	case bare:
		return path, s.Bare
	case strings.ContainsAny(path, "?#"):
		return "", false
	}
	body, ok := strings.CutPrefix(path, s.Path)
	if !ok || strings.Contains(body, "/") {
		return "", false
	}
	return body, true
}

// SigChars: 签名部分的字符数(base64url 不带填充)。
func SigChars(n int) int { return (n*8 + 5) / 6 }

func (s Signed) Verify(body string, fields []Field) (Result, error) {
	parts := strings.Split(body, ".")
	if len(parts) != len(fields)+1 || s.SigBytes < 8 || s.SigBytes > 32 {
		return Result{}, ErrInvalid
	}
	vals, ok := fieldValues(parts[:len(fields)], fields)
	if !ok {
		return Result{}, ErrInvalid
	}
	sigS := parts[len(fields)]
	if len(sigS) != SigChars(s.SigBytes) {
		return Result{}, ErrInvalid
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(sigS)
	if err != nil || len(sig) != s.SigBytes {
		return Result{}, ErrInvalid
	}
	ring, err := secret.Ring(s.Key)
	if err != nil {
		return Result{}, ErrInvalid
	}
	// 每把密钥都算一遍、不提前返回(耗时和哪一把对上无关);比较用常数时间的 hmac.Equal
	okAny := false
	for _, key := range ring {
		if hmac.Equal(sig, SignedMAC(key, s.Domain, parts[:len(fields)], s.SigBytes)) {
			okAny = true
		}
	}
	if !okAny {
		return Result{}, ErrInvalid
	}
	return Result{Fields: vals}, nil
}

// SignedMAC: HMAC-SHA256(key, 域|字段1|字段2…) 的前 n 字节。
func SignedMAC(key []byte, domain string, fields []string, n int) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(domain))
	for _, f := range fields {
		m.Write([]byte{'|'})
		m.Write([]byte(f))
	}
	return m.Sum(nil)[:n]
}

// Issue: 用 key 签的码的本体(印码的工具、测试用;不检查字段的格式)。
func (s Signed) Issue(key []byte, fields ...string) string {
	return strings.Join(fields, ".") + "." + base64.RawURLEncoding.EncodeToString(SignedMAC(key, s.Domain, fields, s.SigBytes))
}
