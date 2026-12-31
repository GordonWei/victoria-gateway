package aiops

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func stamped(lines []string) []LogEntry {
	out := make([]LogEntry, len(lines))
	for i, l := range lines {
		out[i] = LogEntry{Timestamp: time.Unix(int64(i), 0), Line: l}
	}
	return out
}

func countContaining(logs []LogEntry, sub string) int {
	n := 0
	for _, e := range logs {
		if strings.Contains(e.Line, sub) {
			n++
		}
	}
	return n
}

// The quickstart case that went wrong: one container logging both faults,
// with enough checkout ERRORs to fill every slot.
func TestSelectLogLines_ErrorFloodKeepsTheWarning(t *testing.T) {
	var lines []string
	for i := 1; i <= 200; i++ {
		lines = append(lines, "INFO GET /api/cart 200 12ms")
		if i%3 == 0 {
			lines = append(lines, "ERROR checkout failed: connection refused")
		}
		if i%4 == 0 {
			lines = append(lines, "WARN GET /api/search took 4870ms: db pool exhausted")
		}
	}
	got, errs := SelectLogLines(stamped(lines), 40)
	if errs != 66 || len(got) != 40 {
		t.Fatalf("errs=%d len=%d", errs, len(got))
	}
	if n := countContaining(got, "ERROR"); n != 30 {
		t.Errorf("error lines kept = %d, want 30", n)
	}
	if countContaining(got, "db pool exhausted") == 0 {
		t.Error("db pool line did not reach the selection")
	}
	for i := 1; i < len(got); i++ {
		if got[i].Timestamp.Before(got[i-1].Timestamp) {
			t.Fatal("order not preserved")
		}
	}
}

func TestSelectLogLines_UnusedShareGoesBack(t *testing.T) {
	var lines []string
	for i := 0; i < 50; i++ {
		lines = append(lines, fmt.Sprintf("ERROR n=%d", i))
	}
	lines = append(lines, "WARN only one", "INFO only two")
	got, _ := SelectLogLines(stamped(lines), 40)
	if countContaining(got, "ERROR") != 38 || countContaining(got, "only") != 2 {
		t.Errorf("few others: errors=%d others=%d", countContaining(got, "ERROR"), countContaining(got, "only"))
	}

	lines = []string{"ERROR one"}
	for i := 0; i < 60; i++ {
		lines = append(lines, "INFO x")
	}
	got, _ = SelectLogLines(stamped(lines), 40)
	if countContaining(got, "ERROR") != 1 || countContaining(got, "INFO") != 39 {
		t.Errorf("few errors: errors=%d others=%d", countContaining(got, "ERROR"), countContaining(got, "INFO"))
	}
}

// loki.limit above the prompt cap, newest-first input: the prompt must not
// just take the tail of the slice.
func TestBuildPrompt_OverCapKeepsErrorsAndNewest(t *testing.T) {
	logs := []LogEntry{{Timestamp: time.Unix(1000, 0), Line: "WARN newest warning"}}
	for i := 0; i < 150; i++ {
		logs = append(logs, LogEntry{Timestamp: time.Unix(int64(900-i), 0), Line: fmt.Sprintf("INFO n=%d", i)})
	}
	logs = append(logs, LogEntry{Timestamp: time.Unix(1, 0), Line: "ERROR old failure"})
	p, err := buildPrompt(Alert{Labels: map[string]string{"host": "h"}}, logs, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"newest warning", "ERROR old failure", "INFO n=0\n"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(p, "INFO n=149") {
		t.Error("oldest info line should have been dropped")
	}
}

func entriesAt(base time.Time, lines ...string) []LogEntry {
	out := make([]LogEntry, len(lines))
	for i, l := range lines {
		out[i] = LogEntry{Timestamp: base.Add(time.Duration(i) * time.Second), Line: l}
	}
	return out
}

func TestErrorLineMatches(t *testing.T) {
	yes := []string{
		`2026/12/08 01:04:01 ...ls/repo.go:42:GetRepo() [E] dial tcp 192.0.2.50:5432: connect: connection refused`,
		`level=error msg="boom"`,
		`ERROR something broke`,
		`panic: runtime error: index out of range`,
		`Traceback (most recent call last):`,
		`[I] router: completed POST /api/actions/runner.v1.RunnerService/FetchTask 500 Internal Server Error in 3.1ms`,
		`request failed: timeout`,
	}
	no := []string{
		`[I] router: completed GET /info/refs 200 OK in 5.2ms`,
		`level=info msg="started"`,
		`terrors and errands`, // word boundary: not "error"
	}
	for _, l := range yes {
		if !errorLine.MatchString(l) {
			t.Errorf("should match: %s", l)
		}
	}
	for _, l := range no {
		if errorLine.MatchString(l) {
			t.Errorf("should not match: %s", l)
		}
	}
}

func TestSelectLogLines_UnderLimitUnchanged(t *testing.T) {
	logs := entriesAt(time.Unix(0, 0), "a", "[E] b", "c")
	got, errs := SelectLogLines(logs, 10)
	if len(got) != 3 || errs != 1 {
		t.Fatalf("got %d entries, %d errors; want 3, 1", len(got), errs)
	}
}

// The 2026-12-08 shape: an old burst of errors followed by many newer info
// lines. Plain "newest limit lines" would keep only info lines.
func TestSelectLogLines_OldErrorsSurviveNewInfo(t *testing.T) {
	var lines []string
	for i := 0; i < 5; i++ {
		lines = append(lines, fmt.Sprintf("[E] dial tcp db:5432: connection refused #%d", i))
	}
	for i := 0; i < 50; i++ {
		lines = append(lines, fmt.Sprintf("[I] GET /info/refs 200 OK #%d", i))
	}
	got, errs := SelectLogLines(entriesAt(time.Unix(0, 0), lines...), 10)
	if errs != 5 {
		t.Errorf("errors counted = %d, want 5", errs)
	}
	if len(got) != 10 {
		t.Fatalf("kept %d, want 10", len(got))
	}
	nErr := 0
	for _, e := range got {
		if errorLine.MatchString(e.Line) {
			nErr++
		}
	}
	if nErr != 5 {
		t.Errorf("kept %d error lines, want all 5", nErr)
	}
	// The 5 info lines kept are the newest ones, and order is preserved.
	if got[len(got)-1].Line != "[I] GET /info/refs 200 OK #49" {
		t.Errorf("last kept = %q, want the newest info line", got[len(got)-1].Line)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Timestamp.Before(got[i-1].Timestamp) {
			t.Fatalf("order not preserved at %d", i)
		}
	}
}

func TestSelectLogLines_TooManyErrorsKeepsNewestErrors(t *testing.T) {
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, fmt.Sprintf("[E] err #%d", i))
	}
	// Newest-first, as Loki's default direction returns them.
	logs := entriesAt(time.Unix(0, 0), lines...)
	for i, j := 0, len(logs)-1; i < j; i, j = i+1, j-1 {
		logs[i], logs[j] = logs[j], logs[i]
	}
	got, _ := SelectLogLines(logs, 3)
	want := []string{"[E] err #19", "[E] err #18", "[E] err #17"}
	if len(got) != 3 {
		t.Fatalf("kept %d, want 3", len(got))
	}
	for i := range want {
		if got[i].Line != want[i] {
			t.Errorf("kept[%d] = %q, want %q (newest errors, backend order)", i, got[i].Line, want[i])
		}
	}
}
