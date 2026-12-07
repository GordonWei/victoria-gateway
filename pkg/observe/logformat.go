// Package observe holds the gateway's optional observability plumbing:
// JSON log lines and OpenTelemetry tracing. Both are off by default and,
// when off, change nothing about what the gateway prints or does.
package observe

import (
	"context"
	"io"
	"log"
	"log/slog"
	"strings"
	"unicode"
)

// UseJSONLogs makes every log.Printf in the process come out as one JSON
// object per line on w: {"time":..., "level":"INFO", "component":"aiops",
// "msg":"alert ... escalated"}. The call sites stay plain log.Printf; a
// leading lower-case "word: " prefix (the convention the gateway's lines
// follow, e.g. "aiops: ", "outbox: ", "slack actions: ") becomes the
// component attribute so log pipelines can filter on it.
func UseJSONLogs(w io.Writer) {
	h := &componentHandler{next: slog.NewJSONHandler(w, nil)}
	slog.SetDefault(slog.New(h))
	// slog.SetDefault routes the log package through the handler; drop
	// the log package's own timestamp prefix, the handler adds "time".
	log.SetFlags(0)
}

type componentHandler struct{ next slog.Handler }

func (h *componentHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *componentHandler) Handle(ctx context.Context, r slog.Record) error {
	comp, msg := SplitComponent(r.Message)
	if comp == "" {
		return h.next.Handle(ctx, r)
	}
	nr := slog.NewRecord(r.Time, r.Level, msg, r.PC)
	nr.AddAttrs(slog.String("component", comp))
	r.Attrs(func(a slog.Attr) bool { nr.AddAttrs(a); return true })
	return h.next.Handle(ctx, nr)
}

func (h *componentHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &componentHandler{next: h.next.WithAttrs(as)}
}

func (h *componentHandler) WithGroup(name string) slog.Handler {
	return &componentHandler{next: h.next.WithGroup(name)}
}

// SplitComponent splits "aiops: alert x failed" into ("aiops", "alert x
// failed"). The prefix must be short, start with a lower-case letter and
// hold only lower-case letters, digits, spaces, '-' or '_'; anything else
// (a URL, an error text with a colon in it) is left whole.
func SplitComponent(msg string) (component, rest string) {
	i := strings.Index(msg, ": ")
	if i <= 0 || i > 32 {
		return "", msg
	}
	p := msg[:i]
	if !unicode.IsLower(rune(p[0])) {
		return "", msg
	}
	for _, c := range p {
		if !(unicode.IsLower(c) || unicode.IsDigit(c) || c == ' ' || c == '-' || c == '_') {
			return "", msg
		}
	}
	return p, msg[i+2:]
}
