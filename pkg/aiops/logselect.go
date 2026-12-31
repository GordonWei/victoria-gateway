package aiops

import "regexp"

// errorLine matches what an operator would call an error line in the
// common log formats: a level word, Gitea/Go-style [E]/[F] tags,
// level=error key-values, panics and tracebacks, and HTTP 5xx text.
var errorLine = regexp.MustCompile(`(?i)\b(error|err|fatal|panic|exception|critical|crit|failed|failure|traceback)\b|\[(e|f|error|fatal)\]|level=(error|fatal|crit)|\b5\d\d internal server error\b`)

// IsErrorLine reports whether line looks like an error line.
func IsErrorLine(line string) bool { return errorLine.MatchString(line) }

// otherLineShare is the part of the line budget (1/n) held for lines that
// don't look like errors, so a flood of one error can't push out the
// warning that explains it.
const otherLineShare = 4

// SelectLogLines returns at most limit entries of logs and how many error
// lines logs had. Error lines get first claim on all but a quarter of
// limit, which is held for the other lines; whatever one kind doesn't need
// goes to the other. Within each kind the newest by timestamp win, and the
// kept entries stay in the order they came in. limit <= 0 keeps
// everything.
func SelectLogLines(logs []LogEntry, limit int) ([]LogEntry, int) {
	isErr := make([]bool, len(logs))
	errs := 0
	for i, e := range logs {
		if errorLine.MatchString(e.Line) {
			isErr[i] = true
			errs++
		}
	}
	if limit <= 0 || len(logs) <= limit {
		return logs, errs
	}

	reserved := min(limit/otherLineShare, len(logs)-errs)
	errQuota := min(errs, limit-reserved)

	// "Newest" by timestamp, so it doesn't matter whether the backend
	// returned oldest-first or newest-first.
	keep := make([]bool, len(logs))
	pick := func(want bool, n int) {
		for ; n > 0; n-- {
			best := -1
			for i, e := range logs {
				if keep[i] || isErr[i] != want {
					continue
				}
				if best < 0 || e.Timestamp.After(logs[best].Timestamp) {
					best = i
				}
			}
			if best < 0 {
				return
			}
			keep[best] = true
		}
	}
	pick(true, errQuota)
	pick(false, limit-errQuota)

	out := make([]LogEntry, 0, limit)
	for i, e := range logs {
		if keep[i] {
			out = append(out, e)
		}
	}
	return out, errs
}
