// Package i18n holds the fixed strings victoria-gateway shows people —
// notifications, Telegram button labels and replies, the /pending,
// /incidents and /audit pages, the tracker issue body — in the languages
// summary_language accepts.
//
// It is a message table, not an i18n framework. The key of every entry is
// the zh-TW string itself, exactly as the code wrote it before v1.19.0, and
// T returns that key unchanged for zh-TW. That is the whole guarantee the
// default language depends on: a zh-TW gateway sends byte for byte what
// v1.18.0 sent, because for zh-TW nothing is looked up at all.
//
// The other languages are tables keyed by those zh-TW strings. A string
// missing from a table falls back to zh-TW rather than failing, and
// TestTablesCoverEveryCall (which reads every T/Tf/Localize call site in
// the repo) keeps that fallback from ever being reached in practice.
package i18n

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Languages summary_language accepts. "" means ZhTW.
const (
	ZhTW = "zh-TW"
	ZhCN = "zh-CN"
	EN   = "en"
)

// Supported lists the accepted languages in the order config errors and
// docs print them.
var Supported = []string{ZhTW, ZhCN, EN}

// IsSupported reports whether lang is "" (the default) or one of Supported.
func IsSupported(lang string) bool {
	switch lang {
	case "", ZhTW, ZhCN, EN:
		return true
	}
	return false
}

// table returns the translation table for lang, or nil for zh-TW (and
// anything unsupported, which config validation has already rejected).
func table(lang string) map[string]string {
	switch lang {
	case ZhCN:
		return zhCN
	case EN:
		return en
	}
	return nil
}

// T returns s, a zh-TW string, in lang.
func T(lang, s string) string {
	if t := table(lang); t != nil {
		if v, ok := t[s]; ok {
			return v
		}
	}
	return s
}

// Tf is fmt.Sprintf with the format translated first. Translations keep
// the verbs in the same order as the zh-TW format.
func Tf(lang, format string, args ...any) string {
	return fmt.Sprintf(T(lang, format), args...)
}

// Localize returns src with each of snippets (zh-TW substrings of src)
// replaced by its translation. It is how the HTML page templates are
// translated without rewriting them as lookups: for zh-TW src comes back
// untouched. Longer snippets are replaced first so a short one can't cut
// into a longer one that contains it.
func Localize(lang, src string, snippets ...string) string {
	if table(lang) == nil {
		return src
	}
	ordered := append([]string(nil), snippets...)
	sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	pairs := make([]string, 0, 2*len(ordered))
	for _, s := range ordered {
		pairs = append(pairs, s, T(lang, s))
	}
	return strings.NewReplacer(pairs...).Replace(src)
}

// Snippets returns the translatable pieces of an HTML template source:
// every maximal run of text between the characters that delimit markup
// (< > { } " =) that contains a Han character or CJK punctuation (a lone
// "。" after a closing tag still needs translating), with surrounding spaces
// trimmed. Attribute values (placeholder="…") count as runs, which is why
// quote and equals are delimiters too.
func Snippets(src string) []string {
	seen := map[string]bool{}
	var out []string
	for _, run := range strings.FieldsFunc(src, func(r rune) bool {
		return strings.ContainsRune("<>{}\"=", r)
	}) {
		run = strings.TrimSpace(run)
		if run == "" || seen[run] || !hasCJK(run) {
			continue
		}
		seen[run] = true
		out = append(out, run)
	}
	return out
}

// LocalizeTemplate is Localize over src's own Snippets.
func LocalizeTemplate(lang, src string) string {
	return Localize(lang, src, Snippets(src)...)
}

// HasHan reports whether s contains a Han (CJK ideograph) character.
func HasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// hasCJK reports whether s contains a Han character, CJK punctuation
// (U+3000–U+303F) or a full-width form (U+FF00–U+FFEF).
func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || (r >= 0x3000 && r <= 0x303f) || (r >= 0xff00 && r <= 0xffef) {
			return true
		}
	}
	return false
}

// Missing returns the keys lang's table has no entry for. zh-TW has no
// table and never misses.
func Missing(lang string, keys ...string) []string {
	t := table(lang)
	if t == nil {
		return nil
	}
	var out []string
	for _, k := range keys {
		if _, ok := t[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}
