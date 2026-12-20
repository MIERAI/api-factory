package command

import (
	"encoding/hex"
	"testing"

	"apifactory/factory/ir"
)

func TestModelSUNVector(t *testing.T) {
	uid, _ := hex.DecodeString("04DE5F1EACC040")
	if got := hex.EncodeToString(sunMAC(make([]byte, 16), uid, []byte{0x3d, 0, 0}, nil)); got != "94eed9ee65337086" {
		t.Fatalf("SDMMAC %s", got)
	}
}

func TestModelVerify(t *testing.T) {
	v := &ir.Verify{Fields: []ir.VerifyField{{Name: "venue_id", Type: "text", Min: 1, Max: 16}, {Name: "version", Type: "int4", Min: 1, Max: 1<<31 - 1}},
		Methods: []ir.VerifyMethod{{Name: "二维码", Kind: "signed", Key: "K", Domain: "d1", Path: "/v/", SigBytes: 16, Bare: true},
			{Name: "标签", Kind: "sun", Key: "T", Path: "/t/"}}}
	qr, tag := v.Methods[0], v.Methods[1]
	for _, c := range []struct {
		raw, method string
		ok          bool
	}{
		{"https://h/v/" + IssueSigned(qr, false, "V1", "2"), "二维码", true},
		{IssueSigned(qr, true, "V1", "2"), "二维码", true},
		{"https://h" + IssueTag(tag, true, "04DE5F1EACC040", 7, "V1", "2"), "标签", true},
		{"https://h/t/" + IssueSigned(qr, false, "V1", "2"), "", false},
		{"https://h/v/" + IssueSigned(qr, false, "V1", "02"), "", false},
	} {
		r, ok := VerifyCode(v, c.raw)
		if ok != c.ok || r.Method != c.method {
			t.Errorf("%s: %v %+v", c.raw, ok, r)
		}
	}
}
