package dockerlogs

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
)

type fakeContainer struct {
	container
	tty  bool
	logs []string // "<RFC3339Nano> line"
}

// fakeDocker serves the two Engine API calls the client uses.
type fakeDocker struct {
	mu         sync.Mutex
	containers []fakeContainer
	logCalls   []string // container ids whose logs were read
	lastQuery  map[string]string
	gone       map[string]bool // logs answer 404
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/version":
		_, _ = w.Write([]byte(`{"Version":"29.1.0","ApiVersion":"1.52"}`))
	case r.URL.Path == "/containers/json":
		var out []container
		for _, c := range f.containers {
			if r.URL.Query().Get("all") == "1" || c.State == "running" {
				out = append(out, c.container)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/logs"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/logs")
		f.logCalls = append(f.logCalls, id)
		f.lastQuery = map[string]string{}
		for k := range r.URL.Query() {
			f.lastQuery[k] = r.URL.Query().Get(k)
		}
		if f.gone[id] {
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
			return
		}
		for _, c := range f.containers {
			if c.ID != id {
				continue
			}
			text := strings.Join(c.logs, "\n") + "\n"
			if c.tty {
				w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
				_, _ = w.Write([]byte(text))
				return
			}
			// no Content-Type: an older daemon; the client must sniff.
			for i, l := range c.logs {
				stream := byte(1)
				if i%2 == 1 {
					stream = 2
				}
				_, _ = w.Write(frame(stream, l+"\n"))
			}
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func frame(stream byte, payload string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h, payload...)
}

var t0 = time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)

func ts(sec int) string { return t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano) }

func newFake() *fakeDocker {
	return &fakeDocker{gone: map[string]bool{}, containers: []fakeContainer{
		{container: container{ID: "aaa", Names: []string{"/shop-api-1"}, State: "running", Labels: map[string]string{"com.docker.compose.service": "api"}},
			logs: []string{ts(1) + " api started", ts(5) + " ERROR payment refused", ts(9) + " api retry"}},
		{container: container{ID: "bbb", Names: []string{"/postgres"}, State: "running"}, tty: true,
			logs: []string{ts(2) + " db ready", ts(6) + " FATAL too many connections"}},
		{container: container{ID: "ccc", Names: []string{"/worker"}, State: "exited"},
			logs: []string{ts(3) + " worker panic: nil map"}},
		{container: container{ID: "ddd", Names: []string{"/k8s_app_web-7d9_shop_uid_0"}, State: "running", Labels: map[string]string{
			"io.kubernetes.pod.name": "web-7d9", "io.kubernetes.pod.namespace": "shop"}},
			logs: []string{ts(4) + " web 500"}},
	}}
}

func client(t *testing.T, f *fakeDocker, cfg ClientConfig) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg.Endpoint = "tcp://" + strings.TrimPrefix(srv.URL, "http://")
	return NewClient(cfg)
}

func lines(es []aiops.LogEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Line
	}
	return out
}

func query(t *testing.T, c *Client, id aiops.LogIdentity, limit int) []aiops.LogEntry {
	t.Helper()
	es, err := c.QueryRange(context.Background(), id, t0, t0.Add(time.Minute), limit)
	if err != nil {
		t.Fatalf("QueryRange(%+v): %v", id, err)
	}
	return es
}

func TestContainerLabel_ByNameOrComposeService_Multiplexed(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{})
	for _, name := range []string{"shop-api-1", "api"} {
		got := query(t, c, aiops.LogIdentity{Host: "box", Container: name}, 0)
		want := []string{"api started", "ERROR payment refused", "api retry"}
		if strings.Join(lines(got), "|") != strings.Join(want, "|") {
			t.Errorf("container %q: lines = %q, want %q (stdout and stderr frames, no prefix for one container)", name, lines(got), want)
		}
		if !got[1].Timestamp.Equal(t0.Add(5 * time.Second)) {
			t.Errorf("timestamp = %v", got[1].Timestamp)
		}
	}
	q := f.lastQuery
	if q["stdout"] != "1" || q["stderr"] != "1" || q["timestamps"] != "1" || q["since"] != "1796605200.000000000" || q["until"] != "1796605260.000000000" {
		t.Errorf("logs query = %v", q)
	}
}

func TestTTYContainer_RawStream(t *testing.T) {
	c := client(t, newFake(), ClientConfig{})
	got := query(t, c, aiops.LogIdentity{Host: "box", Container: "postgres"}, 0)
	if strings.Join(lines(got), "|") != "db ready|FATAL too many connections" {
		t.Errorf("lines = %q", lines(got))
	}
}

func TestStoppedContainerIsStillRead(t *testing.T) {
	c := client(t, newFake(), ClientConfig{})
	got := query(t, c, aiops.LogIdentity{Host: "box", Container: "worker"}, 0)
	if len(got) != 1 || got[0].Line != "worker panic: nil map" {
		t.Errorf("lines = %q; a crashed container's last lines are what matter most", lines(got))
	}
}

func TestUnknownContainerFindsNothing(t *testing.T) {
	c := client(t, newFake(), ClientConfig{})
	if got := query(t, c, aiops.LogIdentity{Host: "box", Container: "nope"}, 0); len(got) != 0 {
		t.Errorf("got %q, want nothing (the handler then searches the whole host)", lines(got))
	}
}

func TestHostNamedLikeAContainer(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{Host: "box"})
	got := query(t, c, aiops.LogIdentity{Host: "postgres"}, 0)
	if len(got) != 2 || f.logCalls[0] != "bbb" {
		t.Errorf("host=postgres read %v → %q, want only the postgres container", f.logCalls, lines(got))
	}
}

func TestHostWide_RunningOnly_MergedPrefixedNewest(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{Host: "box"})
	got := query(t, c, aiops.LogIdentity{Host: "BOX"}, 4)
	want := []string{"[k8s_app_web-7d9_shop_uid_0] web 500", "[shop-api-1] ERROR payment refused", "[postgres] FATAL too many connections", "[shop-api-1] api retry"}
	if strings.Join(lines(got), "|") != strings.Join(want, "|") {
		t.Errorf("lines = %q\nwant    %q", lines(got), want)
	}
	for _, id := range f.logCalls {
		if id == "ccc" {
			t.Error("host-wide search read a stopped container")
		}
	}
	if f.lastQuery["tail"] != "4" {
		t.Errorf("tail = %q, want the limit", f.lastQuery["tail"])
	}
}

func TestHostWide_OtherHostFindsNothing(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{Host: "box"})
	if got := query(t, c, aiops.LogIdentity{Host: "db-02"}, 0); len(got) != 0 || len(f.logCalls) != 0 {
		t.Errorf("an alert about another machine read %v → %q", f.logCalls, lines(got))
	}
}

func TestHostWide_NoHostConfiguredMeansAnyHost(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{})
	query(t, c, aiops.LogIdentity{Host: "whatever"}, 0)
	if len(f.logCalls) != 3 {
		t.Errorf("read %v, want the 3 running containers", f.logCalls)
	}
}

func TestHostWide_MaxContainers(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{MaxContainers: 2})
	query(t, c, aiops.LogIdentity{Host: "x"}, 0)
	if len(f.logCalls) != 2 {
		t.Errorf("read %d containers, want 2", len(f.logCalls))
	}
}

func TestPodByKubernetesLabels(t *testing.T) {
	c := client(t, newFake(), ClientConfig{})
	if got := query(t, c, aiops.LogIdentity{Namespace: "shop", Pod: "web-7d9"}, 0); len(got) != 1 || got[0].Line != "web 500" {
		t.Errorf("pod: %q", lines(got))
	}
	if got := query(t, c, aiops.LogIdentity{Namespace: "other", Pod: "web-7d9"}, 0); len(got) != 0 {
		t.Errorf("pod in another namespace matched: %q", lines(got))
	}
}

func TestWorkloadAndNamespaceAlertsFindNothing(t *testing.T) {
	f := newFake()
	c := client(t, f, ClientConfig{})
	for _, id := range []aiops.LogIdentity{{Namespace: "shop", Deployment: "web"}, {Namespace: "shop", StatefulSet: "db"}, {Namespace: "shop"}, {}} {
		if got := query(t, c, id, 0); len(got) != 0 {
			t.Errorf("%+v: %q", id, lines(got))
		}
	}
	if len(f.logCalls) != 0 {
		t.Errorf("logs read: %v", f.logCalls)
	}
}

func TestContainerRemovedBetweenListAndRead(t *testing.T) {
	f := newFake()
	f.gone["aaa"] = true
	c := client(t, f, ClientConfig{})
	got := query(t, c, aiops.LogIdentity{Host: "x"}, 0)
	if len(got) != 3 {
		t.Errorf("got %q, want the other running containers' lines", lines(got))
	}
}

func TestUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "vgdock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	srv := &http.Server{Handler: newFake(), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	c := NewClient(ClientConfig{Endpoint: "unix://" + sock})
	if v, err := c.Ping(context.Background()); err != nil || v != "Docker 29.1.0 (API 1.52)" {
		t.Errorf("Ping = %q, %v", v, err)
	}
	if got := query(t, c, aiops.LogIdentity{Container: "api", Host: "h"}, 0); len(got) != 3 {
		t.Errorf("over the socket: %q", lines(got))
	}
}

func TestUnreachableSocketSaysSo(t *testing.T) {
	c := NewClient(ClientConfig{Endpoint: "unix:///nonexistent/docker.sock"})
	_, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "h"}, t0, t0, 0)
	if err == nil || !strings.Contains(err.Error(), "cannot reach the Docker Engine") {
		t.Errorf("err = %v", err)
	}
}

func TestBadEndpointsAndTLSFilesAreReported(t *testing.T) {
	for _, cfg := range []ClientConfig{
		{Endpoint: "ftp://x"},
		{Endpoint: "https://x:2376", CAFile: "/nonexistent/ca.pem"},
		{Endpoint: "https://x:2376", CertFile: "/nonexistent/c.pem", KeyFile: "/nonexistent/k.pem"},
	} {
		c := NewClient(cfg)
		if _, err := c.Ping(context.Background()); err == nil {
			t.Errorf("%+v: Ping succeeded", cfg)
		}
		if _, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "h"}, t0, t0, 0); err == nil {
			t.Errorf("%+v: QueryRange succeeded", cfg)
		}
	}
}

func TestPingFailsWhenListingIsForbidden(t *testing.T) {
	// A socket proxy that allows /version but not containers.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = w.Write([]byte(`{"Version":"29","ApiVersion":"1.52"}`))
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{Endpoint: srv.URL})
	if _, err := c.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("Ping = %v, want the 403 from listing containers", err)
	}
}

func TestDemuxTruncatedFrame(t *testing.T) {
	b := append(frame(1, "one\n"), frame(2, "two-and-more\n")...)
	b = b[:len(b)-5]
	if got := string(demux(b)); got != "one\ntwo-and-" {
		t.Errorf("demux = %q", got)
	}
}

func TestParseLines(t *testing.T) {
	raw := []byte(ts(1) + " a\r\n\nnot-a-timestamp b\n" + ts(2) + "    \n")
	got := parseLines(raw, "c", false)
	if len(got) != 2 || got[0].Line != "a" || got[1].Line != "not-a-timestamp b" || !got[1].Timestamp.IsZero() {
		t.Errorf("parseLines = %+v", got)
	}
	if !bytes.Equal([]byte(parseLines([]byte(ts(1)+" x\n"), "svc", true)[0].Line), []byte("[svc] x")) {
		t.Error("prefix")
	}
}

func TestSocketWithoutPermissionSaysHowToFix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the socket's mode")
	}
	dir, err := os.MkdirTemp("", "vgdock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	defer func() { _ = ln.Close() }()
	if err := os.Chmod(sock, 0); err != nil {
		t.Fatal(err)
	}
	_, err = NewClient(ClientConfig{Endpoint: "unix://" + sock}).Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "group_add") {
		t.Errorf("err = %v, want the group_add hint", err)
	}
}

func TestHostWide_SkipsSelfAndExcluded(t *testing.T) {
	f := newFake()
	f.containers = append(f.containers, fakeContainer{
		container: container{ID: "f00dfeedbeef0123456789", Names: []string{"/victoria-gateway"}, State: "running"},
		logs:      []string{ts(7) + " own startup banner"},
	})
	c := client(t, f, ClientConfig{ExcludeContainers: []string{"k8s_*", "post?res"}})
	c.self = "f00dfeedbeef"
	got := query(t, c, aiops.LogIdentity{Host: "box"}, 0)
	if len(f.logCalls) != 1 || f.logCalls[0] != "aaa" {
		t.Errorf("read %v → %q, want only shop-api-1", f.logCalls, lines(got))
	}
	// Asked for by name, an excluded container is still read.
	if got := query(t, c, aiops.LogIdentity{Host: "box", Container: "postgres"}, 0); len(got) != 2 {
		t.Errorf("by name: %q", lines(got))
	}
}

func TestBadExcludePatternReported(t *testing.T) {
	if _, err := NewClient(ClientConfig{ExcludeContainers: []string{"["}}).Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "exclude_containers") {
		t.Errorf("err = %v", err)
	}
}
