package verify

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/api-factory/runtime/secret"
)

// AN12196(NXP)的 SUN 的例子: 密钥全 0、UID 04DE5F1EACC040、计数器 3D0000(低字节在前 = 61)、空的 MAC 输入 → 94EED9EE65337086。
func TestSUNMACVector(t *testing.T) {
	uid, _ := hex.DecodeString("04DE5F1EACC040")
	got := strings.ToUpper(hex.EncodeToString(SUNMAC(make([]byte, 16), uid, []byte{0x3d, 0, 0}, nil)))
	if got != "94EED9EE65337086" {
		t.Fatalf("SDMMAC = %s, want 94EED9EE65337086", got)
	}
	// RFC 4493 的 CMAC(空的消息、16 字节、40 字节)
	k, _ := hex.DecodeString("2b7e151628aed2a6abf7158809cf4f3c")
	for msg, want := range map[string]string{
		"":                                 "bb1d6929e95937287fa37d129b756746",
		"6bc1bee22e409f96e93d7e117393172a": "070a16b46b4d4144f79bdd9dd04a287c",
		"6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411": "dfa66747de9ae63030ca32611497c827",
	} {
		m, _ := hex.DecodeString(msg)
		if got := hex.EncodeToString(cmac(k, m)); got != want {
			t.Errorf("CMAC(%s) = %s, want %s", msg, got, want)
		}
	}
}

// SDMMAC = CMAC 的第 1、3 … 15 字节(数据手册);两个例子的输入 / 计数器都不是回文,字节顺序读反就对不上。
func TestSUNByteOrder(t *testing.T) {
	// AN12196 rev 2.0 表 5: 密钥全 0、UID 04958CAA5C5E80、SDMReadCtr 080000(低字节在前 = 8)、输入不是空的
	uid, _ := hex.DecodeString("04958CAA5C5E80")
	in := []byte("CEE9A53E3E463EF1F459635736738962&cmac=")
	if got := strings.ToUpper(hex.EncodeToString(SUNMAC(make([]byte, 16), uid, lsb3(8), in))); got != "ECC1E7F6C6C73BF6" {
		t.Errorf("SDMMAC = %s, want ECC1E7F6C6C73BF6", got)
	}
	// 会话密钥 = CMAC(密钥, SV2);URL 里 ctr=000001 → SV2 里 010000
	k, _ := hex.DecodeString("5ACE7E50AB65D5D51FD5BF5A16B8205B")
	sv, _ := hex.DecodeString("3CC300010080" + "04C767F2066180" + hex.EncodeToString(lsb3(1)))
	if got := strings.ToUpper(hex.EncodeToString(cmac(k, sv))); got != "3A3E8110E05311F7A3FCF0D969BF2B48" {
		t.Errorf("session key = %s", got)
	}
	// 整条路: 一个独立写出来的 URL(高字节在前)能认出来,计数器的值也对
	t.Setenv("FACTORY_TEST_SEED", "1")
	master := secret.TestRing("T_TAG_KEYS")[0]
	pre := "V1.2?uid=04C767F2066180&ctr=000102&cmac="
	u, _ := hex.DecodeString("04C767F2066180")
	good := "/t/" + pre + strings.ToUpper(hex.EncodeToString(SUNMAC(TagKey(master, "04C767F2066180"), u, []byte{2, 1, 0}, []byte(pre))))
	set, _, _, tag := testSet()
	if r, err := set.Verify(good); err != nil || r.Counter != 0x102 || r.Code != "V1.2" {
		t.Errorf("Verify = %+v, %v", r, err)
	}
	if got := tag.Issue(master, "04C767F2066180", 0x102, "V1", "2"); got != good {
		t.Errorf("Issue = %s, want %s", got, good)
	}
	wrong := "/t/" + pre + strings.ToUpper(hex.EncodeToString(SUNMAC(TagKey(master, "04C767F2066180"), u, []byte{0, 1, 2}, []byte(pre))))
	if _, err := set.Verify(wrong); err == nil {
		t.Error("a MAC over the MSB-first counter must not verify")
	}
}

func TestTagKeyFor(t *testing.T) {
	m := secret.TestKey("M")
	seen := map[string]bool{string(TagKey(m, "04C767F2066180")): true}
	for _, p := range []string{"admin", "spare-2", "spare-3"} {
		k := TagKeyFor(m, "04c767f2066180", p)
		if len(k) != 16 || seen[string(k)] || string(k) != string(TagKeyFor(m, "04C767F2066180", p)) {
			t.Errorf("%s: bad key", p)
		}
		seen[string(k)] = true
	}
	if string(TagKeyFor(m, "04C767F2066180", "admin")) == string(TagKeyFor(m, "04DE5F1EACC040", "admin")) {
		t.Error("the same key for two tags")
	}
}

func testSet() (Set, Signed, Signed, SUN) {
	qr := Signed{Label: "二维码", Key: "T_CODE_KEYS", Domain: "t-code-v1", Path: "/v/", SigBytes: 16, Bare: true}
	nfc := Signed{Label: "贴纸", Key: "T_CODE_KEYS", Domain: "t-nfc-v1", Path: "/n/", SigBytes: 16}
	tag := SUN{Label: "标签", Key: "T_TAG_KEYS", Path: "/t/"}
	return Set{Fields: []Field{{Name: "venue_id", Min: 1, Max: 16}, {Name: "version", Int: true, Min: 1, Max: 1<<31 - 1}},
		Methods: []Method{qr, nfc, tag}}, qr, nfc, tag
}

func TestVerify(t *testing.T) {
	t.Setenv("FACTORY_TEST_SEED", "1")
	set, qr, nfc, tag := testSet()
	ring := secret.TestRing("T_CODE_KEYS")
	tags := secret.TestRing("T_TAG_KEYS")
	ok := map[string]string{ // 输入 → 期待的方式
		"https://example.com/v/" + qr.Issue(ring[0], "V1", "2"):           "二维码",
		"/v/" + qr.Issue(ring[1], "V1", "2"):                              "二维码", // 旧密钥
		qr.Issue(ring[0], "V1", "2"):                                      "二维码", // 只有本体: 第一个签名码
		"https://h/n/" + nfc.Issue(ring[1], "V1", "2"):                    "贴纸",
		"https://h" + tag.Issue(tags[0], "04de5f1eacc040", 61, "V1", "2"): "标签",
		"https://h" + tag.Issue(tags[1], "04DE5F1EACC040", 62, "V1", "2"): "标签",
	}
	for in, want := range ok {
		r, err := set.Verify(in)
		if err != nil || r.Method != want || r.Text("venue_id") != "V1" || r.Int32("version") != 2 {
			t.Errorf("Verify(%s) = %+v, %v; want %s", in, r, err, want)
		}
	}
	r, _ := set.Verify("https://h" + tag.Issue(tags[0], "04DE5F1EACC040", 0x0A0B0C, "V1", "2"))
	if !r.HasCounter || r.Tag != "04DE5F1EACC040" || r.Counter != 0x0A0B0C {
		t.Errorf("counter: %+v", r)
	}
	if ops := r.CounterOps("REPLAY", secretTime()); len(ops) != 1 || ops[0].Unmet != "REPLAY" {
		t.Errorf("counter ops: %+v", ops)
	}
	good := qr.Issue(ring[0], "V1", "2")
	other := Signed{Domain: "t-code-v1", SigBytes: 16}
	bad := []string{
		"", strings.Repeat("A", MaxInput+1),
		good[:len(good)-1], // 签名短一个字符
		good + "A",         // 长一个字符
		good[:len(good)-1] + flip(good[len(good)-1]), // 改一个字符
		"/n/" + good, // 贴纸的路径 + 二维码的签名(域不同)
		"/x/" + good, "http://h/v/" + good, "https://u@h/v/" + good, "https://h/v/" + good + "?a=1", "https://h/v/a/" + good,
		other.Issue(secret.TestKey("OTHER"), "V1", "2"), // 别的密钥
		qr.Issue(ring[0], "V1", "02"), qr.Issue(ring[0], "V1", "0"), qr.Issue(ring[0], "V.1", "2"), qr.Issue(ring[0], "V1"),
		qr.Issue(ring[0], strings.Repeat("V", 17), "2"),
		"/v/" + Signed{Domain: "t-code-v1", SigBytes: 15}.Issue(ring[0], "V1", "2"), // 截断成 15 字节
		"https://h" + strings.ToLower(tag.Issue(tags[0], "04DE5F1EACC040", 1, "V1", "2")),
		"https://h" + tag.Issue(secret.TestKey("OTHER"), "04DE5F1EACC040", 1, "V1", "2"),
		"https://h" + strings.Replace(tag.Issue(tags[0], "04DE5F1EACC040", 1, "V1", "2"), "V1.2", "V1.3", 1), // 字段也签过名
	}
	for _, in := range bad {
		if r, err := set.Verify(in); err == nil {
			t.Errorf("Verify(%q) = %+v, want invalid", in, r)
		}
	}
	// 错误里不带输入
	_, err := set.Verify("/v/SECRET-ish.1.xxxxxxxxxxxxxxxxxxxxxx")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error leaks the input: %v", err)
	}
}

func flip(c byte) string {
	if c == 'A' {
		return "B"
	}
	return "A"
}

func secretTime() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
