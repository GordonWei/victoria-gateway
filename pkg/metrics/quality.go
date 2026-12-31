package metrics

import (
	"fmt"
	"io"
)

// JudgmentSample is one series of victoria_gateway_judgments.
type JudgmentSample struct {
	Scope   string // local, escalated or unknown
	Verdict string // correct, wrong or unlabeled
	Count   int
}

// SetJudgmentSource makes /metrics include victoria_gateway_judgments,
// read from source at each scrape. Without it the output is unchanged.
func (c *Counters) SetJudgmentSource(source func() ([]JudgmentSample, error)) {
	if c != nil {
		c.judgments.Store(&source)
	}
}

func (c *Counters) writeJudgments(w io.Writer) {
	if c == nil {
		return
	}
	source := c.judgments.Load()
	if source == nil {
		return
	}
	samples, err := (*source)()
	if err != nil {
		// Leave the family out: a zero would read as "nothing judged".
		return
	}
	const name = "victoria_gateway_judgments"
	_, _ = fmt.Fprintf(w, "# HELP %s Captured analyses by whether they were escalated (scope) and a person's verdict. Read from the database, so every replica reports the same numbers.\n# TYPE %s gauge\n", name, name)
	for _, s := range samples {
		_, _ = fmt.Fprintf(w, "%s{scope=\"%s\",verdict=\"%s\"} %d\n", name, escapeLabelValue(s.Scope), escapeLabelValue(s.Verdict), s.Count)
	}
}
