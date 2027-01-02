package command

// 验证(G7,docs/design/g7-code-verify.md)的参考模型: 签名码和计数标签(SUN)的核对、造码。
// 和运行库(runtime/verify)各自独立实现(不调用它): 差分测试比较两边,运行库的错误(不校验签名、只认一把密钥、
// 截断的长度、计数器的方向 …)在这里不会跟着错。

import (
	"crypto/aes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"apifactory/factory/ir"
)

// 计数器的平台表(= 运行库 verify.CounterTable)和它的列。
const (
	CounterTable  = "factory_code_counters"
	WindowTable   = "factory_code_windows" // 写了 乱序 的计数标签(= 运行库 verify.WindowTable)
	CounterOpName = "$计数器"
	TagField      = "$tag"
	CounterField  = "$counter"
	HeadField     = "$code" // 计数标签的码里签过名的固定部分(字段1.字段2…)
)

// Verified: 核对通过的码(字段的值 = 规范值: 文本 / 整数的十进制;Counter < 0 = 静态的码)。
type Verified struct {
	Method  string
	Fields  map[string]any
	Tag     string
	Counter int64
	Head    string
	Old     bool // 用旧的密钥(密钥环的第二把)认出来的
}

// TestKeys: 测试环境的密钥环(= 运行库 secret.TestRing: [SHA-256("api-factory test key|名字"), … 名字 + "|previous"])。
func TestKeys(name string) [][]byte {
	k := func(s string) []byte { h := sha256.Sum256([]byte("api-factory test key|" + s)); return h[:] }
	return [][]byte{k(name), k(name + "|previous")}
}

// VerifyCode: 核对(方式按顺序认,第一个认得这个形状的方式决定结果)。
func VerifyCode(v *ir.Verify, raw string) (Verified, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 512 {
		return Verified{}, false
	}
	path, bare, ok := codeShape(raw)
	if !ok {
		return Verified{}, false
	}
	for _, m := range v.Methods {
		var body string
		switch {
		case bare && (m.Kind != "signed" || !m.Bare):
			continue
		case bare:
			body = path
		default:
			b, ok := strings.CutPrefix(path, m.Path)
			if !ok || strings.Contains(b, "/") || strings.Contains(b, "#") || strings.Contains(b, "?") != (m.Kind == "sun") {
				continue
			}
			body = b
		}
		r, ok := verifyBody(v, m, body)
		if !ok {
			return Verified{}, false
		}
		r.Method = m.Name
		return r, true
	}
	return Verified{}, false
}

func codeShape(raw string) (string, bool, bool) {
	if strings.Contains(raw, "://") {
		rest, ok := strings.CutPrefix(raw, "https://")
		if !ok {
			return "", false, false
		}
		i := strings.IndexByte(rest, '/')
		if i <= 0 || strings.ContainsAny(rest[:i], "@ \\") {
			return "", false, false
		}
		return rest[i:], false, true
	}
	if strings.HasPrefix(raw, "/") {
		return raw, false, true
	}
	if strings.ContainsAny(raw, "/?#") {
		return "", false, false
	}
	return raw, true, true
}

func verifyBody(v *ir.Verify, m ir.VerifyMethod, body string) (Verified, bool) {
	if m.Kind == "sun" {
		head, q, _ := strings.Cut(body, "?")
		vals, ok := codeFields(v, strings.Split(head, "."))
		if !ok || len(q) != len("uid=")+14+len("&ctr=")+6+len("&cmac=")+16 || !strings.HasPrefix(q, "uid=") || q[18:23] != "&ctr=" || q[29:35] != "&cmac=" {
			return Verified{}, false
		}
		uidH, ctrH, macH := q[4:18], q[23:29], q[35:]
		for _, h := range []string{uidH, ctrH, macH} {
			if strings.ToUpper(h) != h {
				return Verified{}, false
			}
		}
		uid, e1 := hex.DecodeString(uidH)
		ctr, e2 := hex.DecodeString(ctrH)
		for i, j := 0, len(ctr)-1; i < j; i, j = i+1, j-1 { // URL 里高字节在前,SV2 里低字节在前
			ctr[i], ctr[j] = ctr[j], ctr[i]
		}
		mac, e3 := hex.DecodeString(macH)
		if e1 != nil || e2 != nil || e3 != nil {
			return Verified{}, false
		}
		input := []byte(body[:len(body)-16])
		for i, k := range TestKeys(m.Key) {
			if hmac.Equal(mac, sunMAC(tagKey(k, uidH), uid, ctr, input)) {
				return Verified{Fields: vals, Tag: uidH, Counter: int64(ctr[0]) | int64(ctr[1])<<8 | int64(ctr[2])<<16, Head: head, Old: i > 0}, true
			}
		}
		return Verified{}, false
	}
	parts := strings.Split(body, ".")
	if len(parts) != len(v.Fields)+1 {
		return Verified{}, false
	}
	vals, ok := codeFields(v, parts[:len(v.Fields)])
	if !ok {
		return Verified{}, false
	}
	sig := parts[len(parts)-1]
	if len(sig) != (m.SigBytes*8+5)/6 {
		return Verified{}, false
	}
	got, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if err != nil {
		return Verified{}, false
	}
	for i, k := range TestKeys(m.Key) {
		if hmac.Equal(got, signedMAC(k, m.Domain, parts[:len(v.Fields)], m.SigBytes)) {
			return Verified{Fields: vals, Counter: -1, Old: i > 0}, true
		}
	}
	return Verified{}, false
}

// codeFields: 字段的文本 → 规范值(文本: A-Z a-z 0-9 _ -,长度;整数: 规范的十进制,范围)。
func codeFields(v *ir.Verify, parts []string) (map[string]any, bool) {
	if len(parts) != len(v.Fields) {
		return nil, false
	}
	out := map[string]any{}
	for i, f := range v.Fields {
		p := parts[i]
		if f.Type != "text" {
			if p == "" || p[0] == '0' || strings.Trim(p, "0123456789") != "" || len(p) > 19 {
				return nil, false
			}
			n, err := strconv.ParseInt(p, 10, 64)
			if err != nil || n < f.Min || n > f.Max {
				return nil, false
			}
			out[f.Name] = strconv.FormatInt(n, 10)
			continue
		}
		if int64(len(p)) < f.Min || int64(len(p)) > f.Max {
			return nil, false
		}
		for _, r := range p {
			if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
				return nil, false
			}
		}
		out[f.Name] = p
	}
	return out, true
}

func signedMAC(key []byte, domain string, fields []string, n int) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(domain + "|" + strings.Join(fields, "|")))
	return m.Sum(nil)[:n]
}

// IssueSigned: 签名码的本体(fields 原样;old = 用测试的旧密钥)。
func IssueSigned(m ir.VerifyMethod, old bool, fields ...string) string {
	k := TestKeys(m.Key)[0]
	if old {
		k = TestKeys(m.Key)[1]
	}
	return strings.Join(fields, ".") + "." + base64.RawURLEncoding.EncodeToString(signedMAC(k, m.Domain, fields, m.SigBytes))
}

// IssueTag: 计数标签的路径部分(<路径>字段?uid=…&ctr=…&cmac=…)。
func IssueTag(m ir.VerifyMethod, old bool, uidHex string, counter int64, fields ...string) string {
	k := TestKeys(m.Key)[0]
	if old {
		k = TestKeys(m.Key)[1]
	}
	uid, _ := hex.DecodeString(uidHex)
	ctr := []byte{byte(counter), byte(counter >> 8), byte(counter >> 16)}
	pre := strings.Join(fields, ".") + fmt.Sprintf("?uid=%s&ctr=%02X%02X%02X&cmac=", uidHex, ctr[2], ctr[1], ctr[0])
	return m.Path + pre + fmt.Sprintf("%X", sunMAC(tagKey(k, uidHex), uid, ctr, []byte(pre)))
}

func tagKey(master []byte, uidHex string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte("api-factory sun|" + uidHex))
	return m.Sum(nil)[:16]
}

func sunMAC(k, uid, ctr, input []byte) []byte {
	sv := append(append([]byte{0x3c, 0xc3, 0x00, 0x01, 0x00, 0x80}, uid...), ctr...)
	full := aesCMAC(aesCMAC(k, sv), input)
	return []byte{full[1], full[3], full[5], full[7], full[9], full[11], full[13], full[15]}
}

// aesCMAC: RFC 4493。
func aesCMAC(key, msg []byte) []byte {
	c, _ := aes.NewCipher(key)
	sub := func(b []byte) []byte {
		out := make([]byte, 16)
		for i := 0; i < 16; i++ {
			out[i] = b[i] << 1
			if i < 15 {
				out[i] |= b[i+1] >> 7
			}
		}
		if b[0]&0x80 != 0 {
			out[15] ^= 0x87
		}
		return out
	}
	l := make([]byte, 16)
	c.Encrypt(l, l)
	k1 := sub(l)
	k2 := sub(k1)
	blocks := [][]byte{}
	for i := 0; i < len(msg); i += 16 {
		end := i + 16
		if end > len(msg) {
			end = len(msg)
		}
		blocks = append(blocks, append([]byte{}, msg[i:end]...))
	}
	if len(blocks) == 0 {
		blocks = [][]byte{{}}
	}
	last := blocks[len(blocks)-1]
	if len(last) == 16 {
		for i := range last {
			last[i] ^= k1[i]
		}
	} else {
		last = append(last, 0x80)
		for len(last) < 16 {
			last = append(last, 0)
		}
		for i := range last {
			last[i] ^= k2[i]
		}
		blocks[len(blocks)-1] = last
	}
	x := make([]byte, 16)
	for _, b := range blocks {
		for i := range x {
			x[i] ^= b[i]
		}
		c.Encrypt(x, x)
	}
	return x
}

// CounterTableOf: 这个命令的计数器写在哪张平台表。
func CounterTableOf(v *ir.Verify) string {
	if v.Window() > 0 {
		return WindowTable
	}
	return CounterTable
}

// CounterOp: 计数标签的码的计数器(= 生成的代码在设计稿的操作前面加的那个写操作)。乱序(Window > 0): 条件由
// windowNext 判定(Cond 只用来说明)。
func CounterOp(v *ir.Verify) ir.CommandOp {
	op := counterOp(v)
	if w := v.Window(); w > 0 {
		op.Table, op.Window, op.Conflict = WindowTable, w, []string{"method", "tag", "code"}
		op.Values = append(op.Values, ir.CommandVal{Column: "code", Type: "text", NotNull: true,
			Expr: &ir.CmdExpr{Op: "verified", Name: HeadField, Type: "text"}},
			ir.CommandVal{Column: "seen", Type: "int8", NotNull: true, Expr: &ir.CmdExpr{Op: "const", Type: "int8", Value: "1"}})
	}
	return op
}

// windowNext: 乱序的窗口: 已有的行(最大的计数、用过的)+ 新的计数 → 新的行;ok = false: 用过了 / 落后太多。
// 和运行库的 SQL 各自独立实现: 这里展开成一组计数再算。
func windowNext(maxOld, seenOld, n int64, size int) (maxNew, seenNew int64, ok bool) {
	used := map[int64]bool{}
	for i := 0; i < size; i++ {
		if seenOld&(1<<i) != 0 {
			used[maxOld-int64(i)] = true
		}
	}
	if used[n] || n <= maxOld-int64(size) {
		return 0, 0, false
	}
	used[n] = true
	maxNew = max(maxOld, n)
	for c := range used {
		if d := maxNew - c; d < int64(size) {
			seenNew |= 1 << d
		}
	}
	return maxNew, seenNew, true
}

func counterOp(v *ir.Verify) ir.CommandOp {
	vv := func(name, typ string) *ir.CmdExpr { return &ir.CmdExpr{Op: "verified", Name: name, Type: typ} }
	return ir.CommandOp{Name: CounterOpName, Kind: "upsert", Table: CounterTable, Conflict: []string{"method", "tag"},
		Values: []ir.CommandVal{
			{Column: "method", Type: "text", NotNull: true, Expr: vv("$method", "text")},
			{Column: "tag", Type: "text", NotNull: true, Expr: vv(TagField, "text")},
			{Column: "counter", Type: "int8", NotNull: true, Expr: vv(CounterField, "int8")},
			{Column: "updated_at", Type: "timestamptz", NotNull: true, Expr: &ir.CmdExpr{Op: "now", Type: "timestamptz"}},
		},
		Cond:  &ir.CmdExpr{Op: "<", Args: []*ir.CmdExpr{{Op: "col", Name: "counter", Type: "int8"}, vv(CounterField, "int8")}},
		Unmet: v.Replay.Reason, UnmetStatus: v.Replay.Status}
}

// VerifiedInputs: 核对的结果放进模型的输入($v.名字)。
func VerifiedInputs(in Inputs, r Verified) {
	for k, x := range r.Fields {
		in[VerifyInputPrefix+k] = x
	}
	in[VerifyInputPrefix+"$method"] = r.Method
	if r.Counter >= 0 {
		in[VerifyInputPrefix+TagField] = r.Tag
		in[VerifyInputPrefix+HeadField] = r.Head
		in[VerifyInputPrefix+CounterField] = strconv.FormatInt(r.Counter, 10)
	}
}
