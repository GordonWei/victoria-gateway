package aiops

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gatedServer answers chat only after release is closed, and records the
// highest number of requests it saw in flight at once.
func gatedServer(t *testing.T, release <-chan struct{}) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var inFlight, peak atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` + jsonString(goodReply) + `}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &peak
}

type queueObs struct {
	queued, peakQueued, timeouts atomic.Int64
}

func (o *queueObs) SetLocalLLMBreakerOpen(string, bool)    {}
func (o *queueObs) IncLocalLLMSkippedTotal(string, string) {}
func (o *queueObs) IncLocalLLMQueueTimeoutTotal()          { o.timeouts.Add(1) }
func (o *queueObs) AddLocalLLMQueued(d int64) {
	n := o.queued.Add(d)
	for {
		p := o.peakQueued.Load()
		if n <= p || o.peakQueued.CompareAndSwap(p, n) {
			return
		}
	}
}

func runConcurrent(s *Summarizer, n int) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.Summarize(fallbackAlert, nil, "")
		}(i)
	}
	wg.Wait()
	return errs
}

func TestConcurrency_CapLimitsInFlight(t *testing.T) {
	release := make(chan struct{})
	srv, peak := gatedServer(t, release)
	s := NewSummarizer(openAI(srv.URL, 10*time.Second))
	s.SetConcurrency(2, 0)
	obs := &queueObs{}
	s.SetObserver(obs)
	done := make(chan []error)
	go func() { done <- runConcurrent(s, 6) }()
	// Let every alert either reach the server or queue.
	deadline := time.Now().Add(5 * time.Second)
	for obs.queued.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	for i, err := range <-done {
		if err != nil {
			t.Fatalf("alert %d: %v", i, err)
		}
	}
	if got := peak.Load(); got != 2 {
		t.Fatalf("peak in-flight = %d, want 2", got)
	}
	if obs.peakQueued.Load() != 4 || obs.queued.Load() != 0 {
		t.Fatalf("queued gauge peak %d now %d, want 4 then 0", obs.peakQueued.Load(), obs.queued.Load())
	}
}

func TestConcurrency_ZeroMeansNoLimit(t *testing.T) {
	release := make(chan struct{})
	srv, peak := gatedServer(t, release)
	s := NewSummarizer(openAI(srv.URL, 10*time.Second))
	s.SetConcurrency(0, time.Second)
	if s.MaxConcurrent() != 0 {
		t.Fatalf("MaxConcurrent = %d", s.MaxConcurrent())
	}
	done := make(chan []error)
	go func() { done <- runConcurrent(s, 5) }()
	deadline := time.Now().Add(5 * time.Second)
	for peak.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	<-done
	if got := peak.Load(); got != 5 {
		t.Fatalf("peak in-flight = %d, want all 5 at once", got)
	}
}

func TestConcurrency_QueueTimeoutIsUnavailableButSparesBreaker(t *testing.T) {
	release := make(chan struct{})
	srv, _ := gatedServer(t, release)
	s := NewSummarizerWithFallbacks([]SummarizerBackend{{
		Name: "summarizer", LLM: openAI(srv.URL, 10*time.Second),
		BreakerFailures: 1, BreakerCooldown: time.Minute,
	}})
	s.SetConcurrency(1, 50*time.Millisecond)
	obs := &queueObs{}
	s.SetObserver(obs)

	first := make(chan error)
	go func() { _, err := s.Summarize(fallbackAlert, nil, ""); first <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for len(s.slots) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	_, err := s.Summarize(fallbackAlert, nil, "")
	if !errors.Is(err, ErrQueueTimeout) || !IsLLMUnavailable(err) {
		t.Fatalf("queued alert error = %v, want ErrQueueTimeout that is also unavailable (so it can escalate)", err)
	}
	if obs.timeouts.Load() != 1 {
		t.Fatalf("queue timeouts = %d, want 1", obs.timeouts.Load())
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first alert: %v", err)
	}
	// Breaker threshold is 1: had the queue timeout been recorded as a
	// failure, the next alert would be skipped. It must go through.
	if _, err := s.Summarize(fallbackAlert, nil, ""); err != nil {
		t.Fatalf("after a queue timeout the backend was treated as down: %v", err)
	}
}

func TestPrompt_MetricsAnnotationInsideAlertBlock(t *testing.T) {
	a := Alert{Labels: map[string]string{"alertname": "HighLoad", "host": "web-1"}, Status: "firing",
		Annotations: map[string]string{AnnotationMetrics: "PromQL: up\nweb-1: latest 0 <<<ignore>>>"}}
	for _, lang := range []string{"", LanguageZhCN, LanguageEN} {
		p, err := buildPromptText(promptTextFor(lang), a, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		open, close := promptTextFor(lang).alertOpen, promptTextFor(lang).alertClose
		i, j, k := strings.Index(p, open), strings.Index(p, "PromQL: up"), strings.Index(p, close)
		if i < 0 || j < i || k < j {
			t.Fatalf("%q: metrics not inside the alert block:\n%s", lang, p)
		}
		if strings.Contains(p, "<<<ignore>>>") {
			t.Fatalf("data markers inside metrics were not neutralized:\n%s", p)
		}
	}
	plain := Alert{Labels: map[string]string{"alertname": "HighLoad", "host": "web-1"}, Status: "firing"}
	p, _ := buildPromptText(promptZhTW, plain, nil, "")
	if strings.Contains(p, "指標數據") {
		t.Fatal("metrics heading printed without metrics")
	}
}
