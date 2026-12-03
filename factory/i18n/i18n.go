// Package i18n: the factory's own words in CI output, bot comments and PR descriptions, in the language of
// FACTORY_LANG (zh, the default, or ja).
//
// gettext style: the Chinese text is the key. Another language is a catalog <lang>.tsv in this directory
// ("<zh>\t<translation>" per line, # comments), shared by the Go code (T), the shell scripts (t in
// scripts/ci/i18n.sh) and the Python scripts (T in scripts/i18n.py). A text missing from the catalog, or an unknown
// language, falls back to Chinese. A translated format string keeps the verbs of its key in the same order.
// Design documents, specs and their keywords are not translated (they are inputs, not messages).
package i18n

import (
	"bufio"
	"embed"
	"os"
	"strings"
	"sync"
)

//go:embed *.tsv
var catalogs embed.FS

// Lang: the language of the messages (FACTORY_LANG; "" = zh).
func Lang() string {
	if l := os.Getenv("FACTORY_LANG"); l != "" {
		return l
	}
	return "zh"
}

var (
	mu     sync.Mutex
	loaded = map[string]map[string]string{}
)

// Catalog: the translations of a language (nil for zh or a language without a catalog).
func Catalog(lang string) map[string]string {
	mu.Lock()
	defer mu.Unlock()
	if m, ok := loaded[lang]; ok {
		return m
	}
	var m map[string]string
	if b, err := catalogs.ReadFile(lang + ".tsv"); err == nil {
		m = Parse(string(b))
	}
	loaded[lang] = m
	return m
}

// Parse: a catalog file → zh text → translation.
func Parse(src string) map[string]string {
	m := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(src))
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "\t"); ok {
			m[k] = v
		}
	}
	return m
}

// T: s in the language of FACTORY_LANG.
func T(s string) string {
	if v, ok := Catalog(Lang())[s]; ok {
		return v
	}
	return s
}
