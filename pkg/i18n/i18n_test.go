package i18n

import (
	"strings"
	"testing"
)

// zh-TW is never looked up: every key comes back as written, so the
// default language can't drift from what the code says.
func TestZhTWIsIdentity(t *testing.T) {
	for k := range zhCN {
		for _, lang := range []string{"", ZhTW, "unsupported"} {
			if got := T(lang, k); got != k {
				t.Errorf("T(%q, %q) = %q", lang, k, got)
			}
		}
	}
	src := "<p>主機 {{.Host}}</p><input placeholder=\"host 子字串\">"
	for _, lang := range []string{"", ZhTW} {
		if got := LocalizeTemplate(lang, src); got != src {
			t.Errorf("LocalizeTemplate(%q) changed the source: %q", lang, got)
		}
	}
}

func TestLocalizeTemplate(t *testing.T) {
	src := `<th>告警名稱</th><input placeholder="host 子字串"><td>{{.Host}}</td><b>確認</b>。`
	got := LocalizeTemplate(EN, src)
	want := `<th>Alert name</th><input placeholder="host substring"><td>{{.Host}}</td><b>Confirm</b>.`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// A short key inside a longer one is not replaced on its own: 確認 is
	// inside 確認時間, which has its own translation.
	if got := LocalizeTemplate(EN, "<th>確認時間</th><b>確認</b>"); got != "<th>Confirmed at</th><b>Confirm</b>" {
		t.Errorf("longer key not preferred: %s", got)
	}
}

func TestSnippets(t *testing.T) {
	got := Snippets(`<h1>⚠️ 待確認事件（{{if .X}}最近{{end}} {{.N}} 筆）</h1><a title="說明 x">ok</a> plain`)
	want := []string{"⚠️ 待確認事件（", "最近", "筆）", "說明 x"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestTfAndSupported(t *testing.T) {
	if got := Tf(EN, "已確認 %d 群、共 %d 筆。", 2, 5); got != "Confirmed 2 group(s), 5 row(s) in total. " {
		t.Errorf("Tf = %q", got)
	}
	for _, l := range []string{"", ZhTW, ZhCN, EN} {
		if !IsSupported(l) {
			t.Errorf("%q not supported", l)
		}
	}
	for _, l := range []string{"zh-cn", "zh_TW", "ja"} {
		if IsSupported(l) {
			t.Errorf("%q supported", l)
		}
	}
}

// Every translation keeps the zh-TW key's format verbs, in order, so Tf
// can never misplace or drop an argument.
func TestTranslationsKeepVerbs(t *testing.T) {
	verbs := func(s string) string {
		var out []string
		for i := 0; i < len(s); i++ {
			if s[i] == '%' && i+1 < len(s) {
				j := i + 1
				for j < len(s) && strings.ContainsRune(".0123456789", rune(s[j])) {
					j++
				}
				if j < len(s) {
					out = append(out, s[i:j+1])
				}
				i = j
			}
		}
		return strings.Join(out, " ")
	}
	for _, tbl := range []map[string]string{zhCN, en} {
		for k, v := range tbl {
			if verbs(k) != verbs(v) {
				t.Errorf("%q → %q: verbs %q vs %q", k, v, verbs(k), verbs(v))
			}
		}
	}
}
