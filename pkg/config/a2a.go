package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// A2A (agent-to-agent) limits. Defaults are what a caller gets without
// asking; hard caps are what no config can exceed.
const (
	A2ADefaultListenAddr          = ":8096"
	A2ADefaultLookbackMinutes     = 15
	A2ADefaultMaxLookbackMinutes  = 60
	A2AHardMaxLookbackMinutes     = 24 * 60
	A2ADefaultMaxExcerptRunes     = 2000
	A2AHardMaxExcerptRunes        = 2000
	A2ADefaultMaxConcurrent       = 2
	A2AHardMaxConcurrent          = 16
	A2ADefaultRequestsPerMinute   = 30
	A2ADefaultMaxTasks            = 200
	A2AHardMaxTasks               = 10000
	A2ADefaultTaskTimeoutSec      = 180
	A2AHardMaxTaskTimeoutSec      = 900
	A2AMinBearerTokenLen          = 32
	A2ASkillTriageAlert           = "triage_alert"
	A2ASkillSearchIncidents       = "search_incidents"
	A2ADefaultEscalationsPerHour  = 10
	A2AHardMaxEscalationsPerHour  = 1000
	a2aDefaultIdentityHeaderLimit = 200
)

// A2ASkills is every skill the A2A server can advertise.
var A2ASkills = []string{A2ASkillTriageAlert, A2ASkillSearchIncidents}

// A2AConfig turns on `victoria-gateway a2a`, an Agent2Agent (A2A) server
// that lets another agent hand victoria-gateway one question ("is
// something wrong with this workload around this time?") and get back a
// summary of the logs. Experimental: the interface may change.
//
// Nil or Enabled false: the subcommand refuses to run. Every default is
// the closed one: no namespace or host may be queried until listed, cloud
// escalation is off, raw log lines are not returned, and the server does
// not start without an audit sink.
type A2AConfig struct {
	Enabled bool `yaml:"enabled"`
	// ListenAddr is where the A2A server listens. "" means ":8096".
	ListenAddr string `yaml:"listen_addr"`
	// PublicURL is the base URL the Agent Card advertises, e.g. the URL a
	// gateway (LiteLLM Agent Gateway, an API gateway) exposes this agent
	// at, so callers never learn the internal address and go around the
	// gateway. "" advertises http://localhost<listen_addr>, which only
	// suits a local test.
	PublicURL string `yaml:"public_url"`
	// BearerToken is the token of the implicit caller "default", allowed
	// every enabled skill. Can come from VICTORIA_GATEWAY_A2A_BEARER_TOKEN.
	BearerToken string `yaml:"bearer_token"`
	// Callers lists named callers, each with its own token and the skills
	// it may use. At least one of BearerToken or Callers is required.
	Callers []A2ACaller `yaml:"callers"`
	// IdentityHeader, if set, names a request header carrying the end
	// caller's identity as asserted by a trusted gateway. It is recorded
	// in the audit log, never used to authorize.
	IdentityHeader *A2AIdentityHeader `yaml:"identity_header"`

	// AllowedNamespaces and AllowedHosts are the only log scopes a caller
	// may ask about. Both empty (the default) means every request is
	// refused. A Kubernetes request needs its namespace listed; a host
	// request needs its host (or the host part of host:port) listed.
	AllowedNamespaces []string `yaml:"allowed_namespaces"`
	AllowedHosts      []string `yaml:"allowed_hosts"`

	// DefaultLookbackMinutes is the log window before the asked-about
	// time when the caller gives none. 0 means 15.
	DefaultLookbackMinutes int `yaml:"default_lookback_minutes"`
	// MaxLookbackMinutes caps the window a caller can ask for. 0 means 60;
	// at most 1440.
	MaxLookbackMinutes int `yaml:"max_lookback_minutes"`

	// IncludeLogExcerpt returns the masked error lines (at most
	// MaxExcerptRunes characters) alongside the summary. Off by default.
	IncludeLogExcerpt bool `yaml:"include_log_excerpt"`
	// MaxExcerptRunes caps the excerpt. 0 means 2000; at most 2000.
	MaxExcerptRunes int `yaml:"max_excerpt_runes"`

	// AllowEscalation lets a triage go to the route's cloud escalation
	// target, and only when the local model itself asks for it:
	// escalation.always_cloud and the judge are not applied to A2A
	// requests, and a caller cannot request the cloud. Off by default.
	AllowEscalation bool `yaml:"allow_escalation"`
	// MaxEscalationsPerHour caps cloud escalations made by this process
	// for A2A requests. 0 means 10.
	MaxEscalationsPerHour int `yaml:"max_escalations_per_hour"`

	// ModelExtraction lets the local model pull namespace/pod/host/time
	// out of a free-text question when the rule-based parser finds no
	// namespace or host. Its answer is checked against the allowlists
	// like any other input. Nil means on.
	ModelExtraction *bool `yaml:"model_extraction"`

	// MaxConcurrent caps triages running at once. 0 means 2; at most 16.
	MaxConcurrent int `yaml:"max_concurrent"`
	// MaxRequestsPerMinute caps new tasks per caller per minute. 0 means
	// 30; negative disables the limit.
	MaxRequestsPerMinute int `yaml:"max_requests_per_minute"`
	// MaxTasks caps finished tasks kept in memory for tasks/get; the
	// oldest are dropped first. 0 means 200; at most 10000.
	MaxTasks int `yaml:"max_tasks"`
	// TaskTimeoutSec bounds one triage. 0 means 180; at most 900.
	TaskTimeoutSec int `yaml:"task_timeout_sec"`

	// AuditStdout writes one JSON line per A2A call to stdout, for
	// deployments without the RAG Postgres audit log. a2a needs at least
	// one audit sink: rag.audit_log or this.
	AuditStdout bool `yaml:"audit_stdout"`
}

// A2ACaller is one named A2A caller.
type A2ACaller struct {
	Name string `yaml:"name"`
	// BearerToken, or BearerTokenEnv naming the environment variable
	// that holds it (preferred: keeps the token out of the file).
	BearerToken    string `yaml:"bearer_token"`
	BearerTokenEnv string `yaml:"bearer_token_env"`
	// Skills this caller may use. Empty means every enabled skill.
	Skills []string `yaml:"skills"`
}

// A2AIdentityHeader is a2a.identity_header.
type A2AIdentityHeader struct {
	// Name of the header, e.g. X-Forwarded-User.
	Name string `yaml:"name"`
	// TrustedCallers lists the callers (by name; "default" for
	// bearer_token) whose requests may carry the header. From anyone
	// else it is ignored.
	TrustedCallers []string `yaml:"trusted_callers"`
}

// A2AEnabled reports whether the a2a block is present and switched on.
func (c *Config) A2AEnabled() bool { return c.A2A != nil && c.A2A.Enabled }

// EffectiveListenAddr returns ListenAddr with its default applied.
func (a *A2AConfig) EffectiveListenAddr() string {
	if a.ListenAddr == "" {
		return A2ADefaultListenAddr
	}
	return a.ListenAddr
}

// EffectivePublicURL returns PublicURL without a trailing slash, or the
// local address when unset.
func (a *A2AConfig) EffectivePublicURL() string {
	if a.PublicURL != "" {
		return strings.TrimRight(a.PublicURL, "/")
	}
	addr := a.EffectiveListenAddr()
	if strings.HasPrefix(addr, ":") {
		addr = "localhost" + addr
	}
	return "http://" + addr
}

func defaultInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// EffectiveDefaultLookbackMinutes and friends apply the documented defaults.
func (a *A2AConfig) EffectiveDefaultLookbackMinutes() int {
	d := defaultInt(a.DefaultLookbackMinutes, A2ADefaultLookbackMinutes)
	if m := a.EffectiveMaxLookbackMinutes(); d > m {
		return m
	}
	return d
}

func (a *A2AConfig) EffectiveMaxLookbackMinutes() int {
	return defaultInt(a.MaxLookbackMinutes, A2ADefaultMaxLookbackMinutes)
}

func (a *A2AConfig) EffectiveMaxExcerptRunes() int {
	return defaultInt(a.MaxExcerptRunes, A2ADefaultMaxExcerptRunes)
}

func (a *A2AConfig) EffectiveMaxConcurrent() int {
	return defaultInt(a.MaxConcurrent, A2ADefaultMaxConcurrent)
}

func (a *A2AConfig) EffectiveMaxRequestsPerMinute() int {
	return defaultInt(a.MaxRequestsPerMinute, A2ADefaultRequestsPerMinute)
}

func (a *A2AConfig) EffectiveMaxTasks() int {
	return defaultInt(a.MaxTasks, A2ADefaultMaxTasks)
}

func (a *A2AConfig) EffectiveTaskTimeoutSec() int {
	return defaultInt(a.TaskTimeoutSec, A2ADefaultTaskTimeoutSec)
}

func (a *A2AConfig) EffectiveMaxEscalationsPerHour() int {
	return defaultInt(a.MaxEscalationsPerHour, A2ADefaultEscalationsPerHour)
}

// ModelExtractionEnabled reports whether model_extraction is on (default).
func (a *A2AConfig) ModelExtractionEnabled() bool {
	return a.ModelExtraction == nil || *a.ModelExtraction
}

// A2AResolvedCaller is a caller with its token resolved.
type A2AResolvedCaller struct {
	Name   string
	Token  string
	Skills []string // never empty: "every skill" is expanded
}

// ResolvedCallers returns every caller with its token, the implicit
// "default" caller first when bearer_token is set.
func (a *A2AConfig) ResolvedCallers() []A2AResolvedCaller {
	var out []A2AResolvedCaller
	if a.BearerToken != "" {
		out = append(out, A2AResolvedCaller{Name: "default", Token: a.BearerToken, Skills: append([]string(nil), A2ASkills...)})
	}
	for _, c := range a.Callers {
		tok := c.BearerToken
		if c.BearerTokenEnv != "" {
			tok = os.Getenv(c.BearerTokenEnv)
		}
		skills := c.Skills
		if len(skills) == 0 {
			skills = A2ASkills
		}
		out = append(out, A2AResolvedCaller{Name: c.Name, Token: tok, Skills: append([]string(nil), skills...)})
	}
	return out
}

var (
	a2aCallerName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	a2aHeaderName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	// a2aScopeName is what a namespace or host allowlist entry may look
	// like: a DNS name, an IP, optionally with a port for hosts.
	a2aScopeName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.:-]{0,251}[A-Za-z0-9])?$`)
)

func (c *Config) validateA2A() error {
	a := c.A2A
	if a == nil || !a.Enabled {
		return nil
	}
	ragAudit := c.RAG != nil && c.RAG.Enabled && c.RAG.AuditEnabled()
	if !ragAudit && !a.AuditStdout {
		return fmt.Errorf("a2a.enabled is true but no audit sink is on — every A2A call is audited: enable rag with audit_log (its default), or set a2a.audit_stdout: true")
	}
	if c.Summarizer.Endpoint == "" {
		return fmt.Errorf("a2a.enabled is true but summarizer.endpoint is empty — A2A triage always runs the local model first and only escalates when it asks to, so a cloud-only config can't serve it")
	}
	if a.PublicURL != "" {
		u, err := url.Parse(a.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("a2a.public_url must be an http(s) URL, got %q", a.PublicURL)
		}
	}
	if _, _, err := net.SplitHostPort(a.EffectiveListenAddr()); err != nil {
		return fmt.Errorf("a2a.listen_addr %q: %v", a.ListenAddr, err)
	}
	if SameListenAddr(a.EffectiveListenAddr(), c.ListenAddr) {
		return fmt.Errorf("a2a.listen_addr %q is the same address as listen_addr", a.EffectiveListenAddr())
	}
	if c.MCP != nil && c.MCP.HTTP != nil && SameListenAddr(a.EffectiveListenAddr(), c.MCP.HTTP.ListenAddr) {
		return fmt.Errorf("a2a.listen_addr %q is the same address as mcp.http.listen_addr", a.EffectiveListenAddr())
	}
	callers := a.ResolvedCallers()
	if len(callers) == 0 {
		return fmt.Errorf("a2a needs a bearer_token (or VICTORIA_GATEWAY_A2A_BEARER_TOKEN) or at least one entry in a2a.callers — the A2A server never runs unauthenticated")
	}
	seenName := map[string]bool{}
	seenTok := map[string]bool{}
	for i, cl := range callers {
		label := fmt.Sprintf("a2a.callers[%d]", i)
		if cl.Name == "default" && a.BearerToken != "" && i == 0 {
			label = "a2a.bearer_token"
		} else if !a2aCallerName.MatchString(cl.Name) {
			return fmt.Errorf("%s.name %q must be 1-64 letters, digits, '.', '_' or '-'", label, cl.Name)
		}
		if seenName[cl.Name] {
			return fmt.Errorf("%s: caller name %q is used twice (\"default\" is the name of a2a.bearer_token)", label, cl.Name)
		}
		seenName[cl.Name] = true
		if len(cl.Token) < A2AMinBearerTokenLen {
			return fmt.Errorf("%s needs a bearer token of at least %d characters (check bearer_token_env is set in the environment)", label, A2AMinBearerTokenLen)
		}
		if seenTok[cl.Token] {
			return fmt.Errorf("%s uses the same bearer token as another caller — give each caller its own", label)
		}
		seenTok[cl.Token] = true
		for _, s := range cl.Skills {
			if !containsString(A2ASkills, s) {
				return fmt.Errorf("%s: unknown skill %q (known: %s)", label, s, strings.Join(A2ASkills, ", "))
			}
		}
	}
	for _, cl := range a.Callers {
		if cl.BearerToken != "" && cl.BearerTokenEnv != "" {
			return fmt.Errorf("a2a.callers %q sets both bearer_token and bearer_token_env — use one", cl.Name)
		}
	}
	if ih := a.IdentityHeader; ih != nil {
		if !a2aHeaderName.MatchString(ih.Name) {
			return fmt.Errorf("a2a.identity_header.name %q is not a valid header name", ih.Name)
		}
		if strings.EqualFold(ih.Name, "Authorization") {
			return fmt.Errorf("a2a.identity_header.name cannot be Authorization")
		}
		if len(ih.TrustedCallers) == 0 {
			return fmt.Errorf("a2a.identity_header needs trusted_callers — a header anyone can send is not an identity")
		}
		for _, n := range ih.TrustedCallers {
			if !seenName[n] {
				return fmt.Errorf("a2a.identity_header.trusted_callers: no caller named %q", n)
			}
		}
	}
	for _, ns := range a.AllowedNamespaces {
		if !a2aScopeName.MatchString(ns) || strings.Contains(ns, ":") {
			return fmt.Errorf("a2a.allowed_namespaces: %q is not a namespace name", ns)
		}
	}
	for _, h := range a.AllowedHosts {
		if !a2aScopeName.MatchString(h) {
			return fmt.Errorf("a2a.allowed_hosts: %q is not a host name or address", h)
		}
	}
	if a.DefaultLookbackMinutes < 0 || a.MaxLookbackMinutes < 0 || a.MaxLookbackMinutes > A2AHardMaxLookbackMinutes {
		return fmt.Errorf("a2a.default_lookback_minutes must be >= 0 and a2a.max_lookback_minutes between 0 and %d", A2AHardMaxLookbackMinutes)
	}
	if a.MaxExcerptRunes < 0 || a.MaxExcerptRunes > A2AHardMaxExcerptRunes {
		return fmt.Errorf("a2a.max_excerpt_runes must be between 0 and %d (0 means %d)", A2AHardMaxExcerptRunes, A2ADefaultMaxExcerptRunes)
	}
	if a.MaxConcurrent < 0 || a.MaxConcurrent > A2AHardMaxConcurrent {
		return fmt.Errorf("a2a.max_concurrent must be between 0 and %d", A2AHardMaxConcurrent)
	}
	if a.MaxTasks < 0 || a.MaxTasks > A2AHardMaxTasks {
		return fmt.Errorf("a2a.max_tasks must be between 0 and %d", A2AHardMaxTasks)
	}
	if a.TaskTimeoutSec < 0 || a.TaskTimeoutSec > A2AHardMaxTaskTimeoutSec {
		return fmt.Errorf("a2a.task_timeout_sec must be between 0 and %d", A2AHardMaxTaskTimeoutSec)
	}
	if a.MaxEscalationsPerHour < 0 || a.MaxEscalationsPerHour > A2AHardMaxEscalationsPerHour {
		return fmt.Errorf("a2a.max_escalations_per_hour must be between 0 and %d", A2AHardMaxEscalationsPerHour)
	}
	if a.AllowEscalation && c.Cloud == nil && len(c.EscalationTargets) == 0 {
		return fmt.Errorf("a2a.allow_escalation is true but no escalation target (cloud or escalation_targets) is configured")
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func applyA2AEnvOverrides(cfg *Config) {
	if cfg.A2A == nil {
		return
	}
	if v := os.Getenv("VICTORIA_GATEWAY_A2A_BEARER_TOKEN"); v != "" {
		cfg.A2A.BearerToken = v
	}
}

// A2AIdentityHeaderLimit is how many characters of an identity header
// value are kept.
const A2AIdentityHeaderLimit = a2aDefaultIdentityHeaderLimit

// ContainsSkill reports whether list holds skill.
func ContainsSkill(list []string, skill string) bool { return containsString(list, skill) }
