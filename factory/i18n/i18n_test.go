package i18n_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"apifactory/factory/exits"
	"apifactory/factory/i18n"
)

var (
	goRe   = regexp.MustCompile(`i18n\.T\(("(?:[^"\\]|\\.)*")\)`)
	shRe   = regexp.MustCompile(`(?:\$\(|\{ )t (?:"([^"]*)"|'([^']*)'|([^\s)"';]+))`)
	pyRe   = regexp.MustCompile(`\bT\("([^"]*)"\)`)
	verbRe = regexp.MustCompile(`%[-+# 0]*[0-9]*(?:\.[0-9]+)?[a-zA-Z%]|\{[^{}]*\}`)
)

// used: every text the factory translates — i18n.T("…") in Go, $(t "…") in the shell scripts, T("…") in Python,
// plus the texts translated by value (the exits' names in factory stats, the coverage case name).
func used(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	out, err := exec.Command("git", "-C", root, "ls-files", "-co", "--exclude-standard").Output()
	if err != nil {
		t.Skip("not a git checkout:", err)
	}
	var keys []string
	for _, f := range strings.Fields(string(out)) {
		base := filepath.Base(f)
		if strings.HasSuffix(f, "_test.go") || base == "i18n.sh" || base == "i18n.py" || base == "i18n.go" {
			continue
		}
		var src []byte
		switch filepath.Ext(f) {
		case ".go", ".sh", ".py":
			if src, err = os.ReadFile(filepath.Join(root, f)); err != nil {
				continue // deleted in the working tree
			}
		default:
			continue
		}
		switch filepath.Ext(f) {
		case ".go":
			for _, m := range goRe.FindAllStringSubmatch(string(src), -1) {
				k, err := strconv.Unquote(m[1])
				if err != nil {
					t.Fatalf("%s: %s: %v", f, m[1], err)
				}
				keys = append(keys, k)
			}
		case ".sh":
			for _, m := range shRe.FindAllStringSubmatch(string(src), -1) {
				keys = append(keys, m[1]+m[2]+m[3])
			}
		case ".py":
			for _, m := range pyRe.FindAllStringSubmatch(string(src), -1) {
				keys = append(keys, m[1])
			}
		}
	}
	for _, ex := range exits.All() {
		keys = append(keys, ex.Name)
	}
	keys = append(keys, "覆盖条件")
	slices.Sort(keys)
	return slices.Compact(keys)
}

func TestCatalogsComplete(t *testing.T) {
	keys := used(t)
	if len(keys) < 60 {
		t.Fatalf("found only %d texts: the scan is broken", len(keys))
	}
	files, _ := filepath.Glob("*.tsv")
	if len(files) == 0 {
		t.Fatal("no catalogs")
	}
	for _, f := range files {
		lang := strings.TrimSuffix(f, ".tsv")
		src, _ := os.ReadFile(f)
		for i, line := range strings.Split(strings.TrimRight(string(src), "\n"), "\n") {
			if line != "" && !strings.HasPrefix(line, "#") && strings.Count(line, "\t") != 1 {
				t.Errorf("%s:%d: want <zh>\\t<translation>", f, i+1)
			}
		}
		cat := i18n.Catalog(lang)
		for _, k := range keys {
			v, ok := cat[k]
			if !ok {
				t.Errorf("%s: no translation for %q", lang, k)
				continue
			}
			if a, b := verbRe.FindAllString(k, -1), verbRe.FindAllString(v, -1); !slices.Equal(a, b) {
				t.Errorf("%s: %q → %q: verbs %v ≠ %v", lang, k, v, a, b)
			}
		}
		for k := range cat {
			if !slices.Contains(keys, k) {
				t.Errorf("%s: %q is translated but not used", lang, k)
			}
		}
	}
}

func TestT(t *testing.T) {
	t.Setenv("FACTORY_LANG", "")
	if got := i18n.T("步骤"); got != "步骤" {
		t.Errorf("zh: %q", got)
	}
	t.Setenv("FACTORY_LANG", "ja")
	if got := i18n.T("步骤"); got != "ステップ" {
		t.Errorf("ja: %q", got)
	}
	if got := i18n.T("没有翻译的文字"); got != "没有翻译的文字" {
		t.Errorf("missing falls back to zh: %q", got)
	}
	t.Setenv("FACTORY_LANG", "xx")
	if got := i18n.T("步骤"); got != "步骤" {
		t.Errorf("unknown language falls back to zh: %q", got)
	}
}

// The shell and Python helpers read the same catalog and agree with T.
func TestShellAndPythonAgree(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	for _, lang := range []string{"zh", "ja"} {
		t.Setenv("FACTORY_LANG", lang)
		want := i18n.T("改动的 API: %d 个")
		cmd := exec.Command("bash", "-c", `source scripts/ci/i18n.sh && t "改动的 API: %d 个"`)
		cmd.Dir = root
		sh, err := cmd.Output()
		if err != nil || string(sh) != want {
			t.Errorf("%s: shell %q (%v), want %q", lang, sh, err, want)
		}
		py := exec.Command("python3", "-c", `import sys; from i18n import T; sys.stdout.write(T("改动的 API: %d 个"))`)
		py.Dir = filepath.Join(root, "scripts")
		out, err := py.Output()
		if err != nil {
			t.Skip("python3:", err)
		}
		if string(out) != want {
			t.Errorf("%s: python %q, want %q", lang, out, want)
		}
	}
}
