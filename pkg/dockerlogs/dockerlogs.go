// Package dockerlogs implements pkg/aiops.LogSource by reading container
// logs straight from a Docker Engine, so a single host (or a small shop
// with no log pipeline at all) can use victoria-gateway without first
// standing up Loki. Selected by config.LogSourceConfig.Type: "docker".
//
// It talks to the Engine API over the unix socket (the default,
// unix:///var/run/docker.sock) or TCP (tcp://, http://, https://, e.g. a
// docker-socket-proxy that only allows container reads). Reading logs
// needs nothing beyond GET /containers/json and GET /containers/{id}/logs;
// see the README for why a read-only socket proxy is the better way to
// hand those to victoria-gateway than the raw socket.
//
// Which container an alert means:
//
//   - a `container` label (LogIdentity.Container): that container, by name
//     or Compose service name, running or not — a crashed container's last
//     lines are usually the most useful thing to read;
//   - a pod (Docker running Kubernetes through cri-dockerd): containers
//     carrying the matching io.kubernetes.pod.name / namespace labels;
//   - only a host: a container with that name or Compose service name if
//     there is one, else, when the host is this Docker host (Host in the
//     config, or any host when that is left empty), every running
//     container on it, merged by time. A host that isn't this Docker host
//     finds nothing rather than another machine's logs.
//
// Deployment / StatefulSet / namespace-only alerts find nothing: Docker
// has no such objects.
package dockerlogs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/glob"
)

// DefaultEndpoint is the local Docker socket.
const DefaultEndpoint = "unix:///var/run/docker.sock"

// defaultMaxContainers caps a host-wide search. Each container is one
// logs request; past a few dozen the alert waits on Docker for little
// gain, and the limit on returned lines cuts most of it anyway.
const defaultMaxContainers = 20

// maxLogBytes bounds what is read from one container's logs request.
// tail already limits lines, but one line can be arbitrarily long.
const maxLogBytes = 4 << 20

// ClientConfig configures a Client.
type ClientConfig struct {
	// Endpoint is unix:///path, tcp://host:port, http://host:port or
	// https://host:port. Empty means DefaultEndpoint.
	Endpoint string
	// Host is the name alerts use for the machine this Docker runs on
	// (their `host` label). Empty: any host-only alert is taken to be
	// about this machine.
	Host string
	// MaxContainers caps a host-wide search. 0 means 20.
	MaxContainers int
	// ExcludeContainers are glob patterns (* and ?) of container or
	// Compose service names a host-wide search skips: log shippers,
	// monitoring agents, anything whose chatter only gets in the way.
	// victoria-gateway's own container is always skipped.
	ExcludeContainers []string
	// TLS files for an https:// endpoint; all optional. CAFile verifies
	// the daemon, CertFile+KeyFile authenticate to it.
	CAFile, CertFile, KeyFile string
	// Timeout bounds one QueryRange. 0 means 15s.
	Timeout time.Duration
}

// Client reads container logs from one Docker Engine.
type Client struct {
	base          string // http://docker or http(s)://host:port
	host          string
	maxContainers int
	exclude       []*regexp.Regexp
	// self is this process's hostname, which inside a container is the
	// start of its container ID: a host-wide search skips it, so
	// victoria-gateway's own log lines never end up in an analysis.
	self       string
	httpClient *http.Client
	timeout    time.Duration
	// loadErr is a bad endpoint or unreadable TLS file, reported on first
	// use like the other log sources do.
	loadErr error
}

// NewClient builds a Client. It never fails: a bad endpoint or TLS file
// is reported by the first QueryRange or Ping.
func NewClient(cfg ClientConfig) *Client {
	c := &Client{host: cfg.Host, maxContainers: cfg.MaxContainers, timeout: cfg.Timeout}
	if c.maxContainers <= 0 {
		c.maxContainers = defaultMaxContainers
	}
	if c.timeout <= 0 {
		c.timeout = 15 * time.Second
	}
	base, transport, err := transportFor(cfg)
	c.base, c.loadErr = base, err
	for _, p := range cfg.ExcludeContainers {
		re, gerr := glob.Compile(p)
		if gerr != nil {
			if c.loadErr == nil {
				c.loadErr = fmt.Errorf("docker: exclude_containers %q: %w", p, gerr)
			}
			continue
		}
		c.exclude = append(c.exclude, re)
	}
	c.self, _ = os.Hostname()
	c.httpClient = &http.Client{Transport: transport}
	return c
}

func transportFor(cfg ClientConfig) (string, *http.Transport, error) {
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", t, fmt.Errorf("docker: endpoint %q: %w", endpoint, err)
	}
	switch u.Scheme {
	case "unix":
		path := u.Path
		if path == "" {
			path = u.Host + u.Path
		}
		t.Proxy = nil
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
		return "http://docker", t, nil
	case "tcp", "http":
		return "http://" + u.Host, t, nil
	case "https":
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if cfg.CAFile != "" {
			pem, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return "", t, fmt.Errorf("docker: read ca_file: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return "", t, fmt.Errorf("docker: ca_file %s holds no PEM certificate", cfg.CAFile)
			}
			tc.RootCAs = pool
		}
		if cfg.CertFile != "" || cfg.KeyFile != "" {
			cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
			if err != nil {
				return "", t, fmt.Errorf("docker: load client certificate: %w", err)
			}
			tc.Certificates = []tls.Certificate{cert}
		}
		t.TLSClientConfig = tc
		return "https://" + u.Host, t, nil
	default:
		return "", t, fmt.Errorf("docker: endpoint %q: scheme must be unix, tcp, http or https", endpoint)
	}
}

// container is the part of GET /containers/json this needs.
type container struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

func (ct container) names() []string {
	out := make([]string, 0, len(ct.Names)+1)
	for _, n := range ct.Names {
		out = append(out, strings.TrimPrefix(n, "/"))
	}
	if s := ct.Labels["com.docker.compose.service"]; s != "" {
		out = append(out, s)
	}
	return out
}

func (ct container) named(name string) bool {
	if name == "" {
		return false
	}
	for _, n := range ct.names() {
		if n == name {
			return true
		}
	}
	return false
}

func (ct container) display() string {
	if len(ct.Names) > 0 {
		return strings.TrimPrefix(ct.Names[0], "/")
	}
	if len(ct.ID) > 12 {
		return ct.ID[:12]
	}
	return ct.ID
}

// Ping checks the daemon answers and returns its version, for doctor.
func (c *Client) Ping(ctx context.Context) (string, error) {
	if c.loadErr != nil {
		return "", c.loadErr
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	body, err := c.get(ctx, "/version", 1<<16)
	if err != nil {
		return "", err
	}
	var v struct {
		Version    string `json:"Version"`
		APIVersion string `json:"ApiVersion"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", fmt.Errorf("docker: decode /version: %w", err)
	}
	// Listing is what QueryRange needs first; a socket proxy that allows
	// /version but not containers would otherwise pass doctor and fail
	// on the first alert.
	if _, err := c.get(ctx, "/containers/json?limit=1", 1<<20); err != nil {
		return "", err
	}
	return fmt.Sprintf("Docker %s (API %s)", v.Version, v.APIVersion), nil
}

// QueryRange implements aiops.LogSource.
func (c *Client) QueryRange(ctx context.Context, id aiops.LogIdentity, start, end time.Time, limit int) ([]aiops.LogEntry, error) {
	if c.loadErr != nil {
		return nil, c.loadErr
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	targets, err := c.targets(ctx, id)
	if err != nil || len(targets) == 0 {
		return nil, err
	}
	var all []aiops.LogEntry
	for _, ct := range targets {
		entries, err := c.containerLogs(ctx, ct, start, end, limit, len(targets) > 1)
		if err != nil {
			return nil, err
		}
		all = append(all, entries...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Timestamp.Before(all[j].Timestamp) })
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:] // newest lines, like Loki's default direction
	}
	return all, nil
}

// targets picks the containers an alert is about; see the package doc.
func (c *Client) targets(ctx context.Context, id aiops.LogIdentity) ([]container, error) {
	switch {
	case id.Container != "":
		return c.list(ctx, true, func(ct container) bool { return ct.named(id.Container) })
	case id.Pod != "":
		return c.list(ctx, true, func(ct container) bool {
			if ct.Labels["io.kubernetes.pod.name"] != id.Pod {
				return false
			}
			return id.Namespace == "" || ct.Labels["io.kubernetes.pod.namespace"] == id.Namespace
		})
	case id.Deployment != "" || id.StatefulSet != "" || id.Namespace != "":
		return nil, nil
	case id.Host == "":
		return nil, nil
	}
	byName, err := c.list(ctx, true, func(ct container) bool { return ct.named(id.Host) })
	if err != nil || len(byName) > 0 {
		return byName, err
	}
	if c.host != "" && !strings.EqualFold(c.host, id.Host) {
		return nil, nil
	}
	running, err := c.list(ctx, false, func(ct container) bool { return !c.skipped(ct) })
	if len(running) > c.maxContainers {
		running = running[:c.maxContainers]
	}
	return running, err
}

func (c *Client) list(ctx context.Context, all bool, keep func(container) bool) ([]container, error) {
	path := "/containers/json"
	if all {
		path += "?all=1"
	}
	body, err := c.get(ctx, path, 16<<20)
	if err != nil {
		return nil, err
	}
	var cs []container
	if err := json.Unmarshal(body, &cs); err != nil {
		return nil, fmt.Errorf("docker: decode container list: %w", err)
	}
	var out []container
	for _, ct := range cs {
		if keep(ct) {
			out = append(out, ct)
		}
	}
	return out, nil
}

func (c *Client) containerLogs(ctx context.Context, ct container, start, end time.Time, limit int, prefix bool) ([]aiops.LogEntry, error) {
	q := url.Values{}
	q.Set("stdout", "1")
	q.Set("stderr", "1")
	q.Set("timestamps", "1")
	q.Set("since", unixArg(start))
	q.Set("until", unixArg(end))
	if limit > 0 {
		q.Set("tail", strconv.Itoa(limit))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/containers/"+url.PathEscape(ct.ID)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("docker: build logs request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: logs of %s: %w", ct.display(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLogBytes))
	if err != nil {
		return nil, fmt.Errorf("docker: read logs of %s: %w", ct.display(), err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil // removed between listing and reading
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker: logs of %s: HTTP %d: %s", ct.display(), resp.StatusCode, truncate(body, 200))
	}
	raw := body
	if multiplexed(resp.Header.Get("Content-Type"), body) {
		raw = demux(body)
	}
	return parseLines(raw, ct.display(), prefix), nil
}

// skipped reports whether a host-wide search leaves ct out: it is this
// process's own container, or matches exclude_containers.
func (c *Client) skipped(ct container) bool {
	if len(c.self) >= 12 && strings.HasPrefix(ct.ID, c.self) {
		return true
	}
	for _, re := range c.exclude {
		for _, n := range ct.names() {
			if re.MatchString(n) {
				return true
			}
		}
	}
	return false
}

// unixArg formats t the way the logs endpoint's since/until take it.
func unixArg(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

// multiplexed reports whether body is Docker's stdout/stderr frame
// stream (a container without a TTY) rather than raw text. Newer daemons
// say so in Content-Type; older ones don't, so the first frame header is
// checked too: stream byte 0–2, three zero bytes.
func multiplexed(contentType string, body []byte) bool {
	switch {
	case strings.Contains(contentType, "multiplexed-stream"):
		return true
	case strings.Contains(contentType, "raw-stream"):
		return false
	}
	return len(body) >= 8 && body[0] <= 2 && body[1] == 0 && body[2] == 0 && body[3] == 0
}

// demux joins the payloads of a multiplexed stream, stdout and stderr
// alike. A truncated final frame keeps what arrived.
func demux(b []byte) []byte {
	var out bytes.Buffer
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		b = b[8:]
		if n > len(b) {
			n = len(b)
		}
		out.Write(b[:n])
		b = b[n:]
	}
	return out.Bytes()
}

// parseLines splits "<RFC3339Nano> <line>" rows. With prefix (a
// host-wide search) each line starts with its container's name, so the
// model can tell which service said what.
func parseLines(raw []byte, name string, prefix bool) []aiops.LogEntry {
	var out []aiops.LogEntry
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64<<10), maxLogBytes)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			continue
		}
		var ts time.Time
		if sp := strings.IndexByte(line, ' '); sp > 0 {
			if t, err := time.Parse(time.RFC3339Nano, line[:sp]); err == nil {
				ts, line = t, line[sp+1:]
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if prefix {
			line = "[" + name + "] " + line
		}
		out = append(out, aiops.LogEntry{Timestamp: ts, Line: line})
	}
	return out
}

func (c *Client) get(ctx context.Context, path string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, fmt.Errorf("docker: build request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		var ne *net.OpError
		if errors.As(err, &ne) && ne.Op == "dial" {
			if errors.Is(err, os.ErrPermission) {
				// The image runs as a non-root user; the socket is
				// root-owned with group docker (or group 0 on Docker
				// Desktop).
				return nil, fmt.Errorf("docker: no permission to use the Docker socket: give the container the socket's group (group_add with the number from `stat -c %%g /var/run/docker.sock`), or point endpoint at a read-only docker-socket-proxy: %w", err)
			}
			return nil, fmt.Errorf("docker: cannot reach the Docker Engine (is the socket mounted, or the endpoint right?): %w", err)
		}
		return nil, fmt.Errorf("docker: GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, max))
	if err != nil {
		return nil, fmt.Errorf("docker: read %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker: GET %s: HTTP %d: %s", path, resp.StatusCode, truncate(body, 200))
	}
	return body, nil
}

func truncate(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
