package server

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Agent CLIs run on accounts with usage limits (Claude's 5-hour and weekly
// limits, Codex's usage limits, Gemini quotas). When a session hits one, the
// machine's card shows it, and no new work goes to that agent on that machine
// until the limit resets: otherwise it would take issue after issue only to
// fail each at once and block them. Limits are recognised in the events the
// runner relays, so this works with every runner version.

// BackendLimit is an upstream limit an agent on a machine ran into.
type BackendLimit struct {
	Message  string `json:"message"`
	Kind     string `json:"kind,omitempty"`      // e.g. five_hour, seven_day (Claude)
	ResetsAt int64  `json:"resets_at,omitempty"` // ms; 0 = unknown
	At       int64  `json:"at"`                  // ms, when it was seen
	RunID    string `json:"run_id,omitempty"`
	Warning  bool   `json:"warning,omitempty"` // close to the limit; still works
	// Login is whose limit it is: it goes when the machine changes accounts. Stored, not shown.
	Login *agentLogin `json:"login,omitempty"`
}

// agentLogin is what a machine reports about the account an agent runs on.
type agentLogin struct {
	Auth    string `json:"auth,omitempty"`
	Account string `json:"account,omitempty"`
	TokenID string `json:"token_id,omitempty"`
}

// of reports whether the limit was seen on that login. What one side doesn't
// know (an older runner, nothing reported yet) is no difference.
func (l *BackendLimit) of(a agentLogin) bool {
	same := func(x, y string) bool { return x == "" || y == "" || x == y }
	return l == nil || l.Login == nil || same(l.Login.Auth, a.Auth) && same(l.Login.Account, a.Account) && same(l.Login.TokenID, a.TokenID)
}

// Without a known reset time, try again after this long (a session that hits
// the limit again sets it again).
const (
	limitRetry     = time.Hour
	rateLimitRetry = 5 * time.Minute // short-term rate limits (HTTP 429)
	warningShown   = 6 * time.Hour
)

// active reports whether the limit still applies at t (ms).
func (l *BackendLimit) active(t int64) bool {
	if l == nil {
		return false
	}
	if l.ResetsAt > 0 {
		return l.ResetsAt > t
	}
	if l.Warning {
		return t-l.At < warningShown.Milliseconds()
	}
	return t-l.At < limitRetry.Milliseconds()
}

// blocks: no new sessions on this agent while it holds.
func (l *BackendLimit) blocks(t int64) bool { return l.active(t) && !l.Warning }

func parseLimits(raw string) map[string]*BackendLimit {
	m := map[string]*BackendLimit{}
	json.Unmarshal([]byte(raw), &m)
	return m
}

// applyLimits attaches the limits in force to a machine's agents.
func applyLimits(n *Node, raw string) {
	lims, t := parseLimits(raw), now()
	for i := range n.Backends {
		b := &n.Backends[i]
		b.login = agentLogin{Auth: b.AuthText, Account: b.Account, TokenID: b.TokenID}
		b.TokenID = ""
		if l := lims[b.ID]; l.active(t) && l.of(b.login) {
			l.Login = nil
			b.Limit = l
			if !l.Warning {
				b.Usable = false
			}
		}
	}
}

// setBackendLimit records (l != nil) or clears a limit of an agent on a machine.
func (s *Server) setBackendLimit(nodeID, backend string, l *BackendLimit) {
	if backend == "" {
		backend = "claude"
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	var raw string
	s.db.QueryRow(`SELECT backend_limits FROM nodes WHERE id=?`, nodeID).Scan(&raw)
	m := parseLimits(raw)
	old := m[backend]
	if n, err := s.node(nodeID); l != nil && err == nil {
		for _, b := range n.Backends {
			if b.ID == backend {
				l.Login = &b.login
				if !old.of(b.login) {
					old = nil // another account's
				}
			}
		}
	}
	t := now()
	switch {
	case l == nil && old == nil:
		return
	case l == nil:
		delete(m, backend)
	case l.Warning && old.blocks(t):
		return // a warning doesn't lift a limit
	default:
		if old.active(t) && old.Message == l.Message && old.Kind == l.Kind && old.ResetsAt == l.ResetsAt && old.Warning == l.Warning {
			return // seen again (every turn reports it): nothing new to show
		}
		m[backend] = l
	}
	for k, v := range m { // drop the stale ones
		if !v.active(t) {
			delete(m, k)
		}
	}
	s.db.Exec(`UPDATE nodes SET backend_limits=? WHERE id=?`, jsonStr(m), nodeID)
	s.emit(event{Type: "nodes"})
	switch {
	case l == nil:
		s.logf("%s: %s is usable again", nodeID, backendLabels[backend])
		s.workAvailable()
	case !l.Warning:
		s.logf("%s: %s hit a usage limit: %s", nodeID, backendLabels[backend], l.Message)
	}
}

// limitFromEvent looks at one relayed session event. It returns a limit,
// or clear when the event shows the agent works (a successful turn).
func limitFromEvent(typ string, data []byte) (l *BackendLimit, clear bool) {
	switch typ {
	case "rate_limit_event": // Claude Code's stream-json
		var ev struct {
			Info struct {
				Status        string   `json:"status"` // allowed | allowed_warning | rejected
				ResetsAt      int64    `json:"resetsAt"`
				Type          string   `json:"rateLimitType"`
				Utilization   *float64 `json:"utilization"`
				OverageStatus string   `json:"overageStatus"`
			} `json:"rate_limit_info"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return nil, false
		}
		in := ev.Info
		what := limitKindText(in.Type)
		reset := secsOrMs(in.ResetsAt)
		switch in.Status {
		case "rejected":
			if in.OverageStatus == "allowed" || in.OverageStatus == "allowed_warning" {
				return &BackendLimit{Message: what + " reached — running on extra usage", Kind: in.Type, ResetsAt: reset, At: now(), Warning: true}, false
			}
			return &BackendLimit{Message: what + " reached", Kind: in.Type, ResetsAt: reset, At: now()}, false
		case "allowed_warning":
			msg := "close to the " + strings.ToLower(what)
			if in.Utilization != nil {
				u := *in.Utilization
				if u <= 1 {
					u *= 100
				}
				msg = fmt.Sprintf("%.0f%% of the %s used", u, strings.ToLower(what))
			}
			return &BackendLimit{Message: msg, Kind: in.Type, ResetsAt: reset, At: now(), Warning: true}, false
		}
		return nil, false
	case "result":
		var ev struct {
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return nil, false
		}
		if !ev.IsError {
			return nil, true
		}
		return limitFromText(ev.Result), false
	}
	return nil, false
}

func limitKindText(t string) string {
	switch t {
	case "five_hour":
		return "5-hour limit"
	case "seven_day":
		return "Weekly limit"
	case "seven_day_opus":
		return "Weekly Opus limit"
	case "seven_day_sonnet":
		return "Weekly Sonnet limit"
	case "overage":
		return "Extra usage limit"
	}
	return "Usage limit"
}

var (
	// account limits: wait for the reset
	usageLimitRe = regexp.MustCompile(`(?i)usage limit|hit your (?:\w+ )?limit|(?:weekly|5-hour|five-hour|daily|monthly|session|opus|sonnet) limit|limit (?:reached|exceeded)|quota (?:exceeded|exhausted)|exceeded your (?:current )?quota|resource_exhausted|resource has been exhausted|out of credits|credit balance is too low|insufficient_quota|usage_limit_reached`)
	// short-term rate limits
	rateLimitRe = regexp.MustCompile(`(?i)rate[ _-]?limit(?:ed|_error| exceeded| reached)|too many requests|\b429\b`)
)

// limitFromText recognises a limit in an agent's error message.
func limitFromText(text string) *BackendLimit {
	if len(text) > 3000 { // the end of a long stderr tail holds the error
		text = text[len(text)-3000:]
	}
	t := now()
	switch {
	case usageLimitRe.MatchString(text):
		return &BackendLimit{Message: limitMessage(text), ResetsAt: resetFromText(text, time.UnixMilli(t)), At: t}
	case rateLimitRe.MatchString(text):
		reset := resetFromText(text, time.UnixMilli(t))
		if reset == 0 {
			reset = t + rateLimitRetry.Milliseconds()
		}
		return &BackendLimit{Message: limitMessage(text), ResetsAt: reset, At: t}
	}
	return nil
}

// limitMessage is the line of the error that names the limit.
func limitMessage(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	best := lines[len(lines)-1]
	for _, l := range lines {
		if usageLimitRe.MatchString(l) || rateLimitRe.MatchString(l) {
			best = l
			break
		}
	}
	best = strings.TrimSpace(best)
	if i := strings.Index(best, "|"); i > 0 && epochAfterBar.MatchString(best[i:]) { // "Claude AI usage limit reached|1734567890"
		best = best[:i]
	}
	if len(best) > 300 {
		best = best[:300] + "…"
	}
	return best
}

var (
	epochAfterBar = regexp.MustCompile(`^\|(\d{10,13})\b`)
	epochRe       = regexp.MustCompile(`\|(\d{10,13})\b`)
	retryInRe     = regexp.MustCompile(`(?i)(?:try again|retry|resets?|available again)\s+in\s+((?:\d+(?:\.\d+)?\s*(?:days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b[\s,and]*)+)`)
	durPartRe     = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
	// "resets 3pm", "resets at 3:30 pm", "resets Dec 18, 3pm (Europe/Berlin)", "resets Dec 18 at 15:00"
	resetsAtRe = regexp.MustCompile(`(?i)resets?\s+(?:at\s+|on\s+)?(?:([A-Z][a-z]{2,8})\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(?:at\s+)?)?(\d{1,2})(?::(\d{2}))?\s*([ap]\.?m\.?)?(?:\s*\(([A-Za-z_]+(?:/[A-Za-z_+-]+)*)\))?`)
	retryDelayRe = regexp.MustCompile(`"?retryDelay"?\s*:\s*"(\d+(?:\.\d+)?)s"`)
)

// resetFromText finds when a limit resets (ms), or 0.
func resetFromText(text string, t time.Time) int64 {
	if m := epochRe.FindStringSubmatch(text); m != nil {
		v, _ := strconv.ParseInt(m[1], 10, 64)
		return secsOrMs(v)
	}
	if m := retryInRe.FindStringSubmatch(text); m != nil {
		var d time.Duration
		for _, p := range durPartRe.FindAllStringSubmatch(m[1], -1) {
			v, _ := strconv.ParseFloat(p[1], 64)
			var unit time.Duration
			switch u := strings.ToLower(p[2]); {
			case strings.HasPrefix(u, "d"):
				unit = 24 * time.Hour
			case strings.HasPrefix(u, "h"):
				unit = time.Hour
			case strings.HasPrefix(u, "m"):
				unit = time.Minute
			default:
				unit = time.Second
			}
			d += time.Duration(v * float64(unit))
		}
		if d > 0 {
			return t.Add(d).UnixMilli()
		}
	}
	if m := retryDelayRe.FindStringSubmatch(text); m != nil {
		v, _ := strconv.ParseFloat(m[1], 64)
		return t.Add(time.Duration(v * float64(time.Second))).UnixMilli()
	}
	if m := resetsAtRe.FindStringSubmatch(text); m != nil {
		return resetClock(m, t)
	}
	return 0
}

// resetClock turns "Dec 18, 3pm (Europe/Berlin)" into the next such moment.
func resetClock(m []string, t time.Time) int64 {
	loc := t.Location()
	if m[6] != "" {
		if l, err := time.LoadLocation(m[6]); err == nil {
			loc = l
		}
	}
	t = t.In(loc)
	hour, _ := strconv.Atoi(m[3])
	min, _ := strconv.Atoi(m[4])
	if ap := strings.ToLower(strings.ReplaceAll(m[5], ".", "")); ap != "" {
		if hour < 1 || hour > 12 {
			return 0
		}
		hour %= 12
		if ap == "pm" {
			hour += 12
		}
	}
	if hour > 23 || min > 59 {
		return 0
	}
	y, mon, day := t.Date()
	dated := false
	if m[1] != "" {
		pm, err := time.Parse("Jan", m[1][:3])
		d, _ := strconv.Atoi(m[2])
		if err != nil || d < 1 || d > 31 {
			return 0
		}
		mon, day, dated = pm.Month(), d, true
	}
	r := time.Date(y, mon, day, hour, min, 0, 0, loc)
	for i := 0; !r.After(t) && i < 2; i++ { // the next such moment
		if dated {
			r = r.AddDate(1, 0, 0)
		} else {
			r = r.AddDate(0, 0, 1)
		}
	}
	return r.UnixMilli()
}

// secsOrMs normalises a Unix time in seconds or milliseconds to ms.
func secsOrMs(v int64) int64 {
	if v > 0 && v < 1e12 {
		return v * 1000
	}
	return v
}

// limitNote explains machines that can't run an agent because of limits, for
// "why doesn't it start".
func limitNote(ns []*Node) string {
	var out []string
	t := now()
	for _, n := range ns {
		for _, b := range n.Backends {
			if b.Limit.blocks(t) {
				s := fmt.Sprintf("%s on %s", backendLabels[b.ID], n.Name)
				if b.Limit.ResetsAt > 0 {
					s += " until " + time.UnixMilli(b.Limit.ResetsAt).Format("Jan 2 15:04")
				}
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "usage limit reached: " + strings.Join(out, ", ")
}

// clearLimitAfterSuccess lifts a limit once a turn on that agent succeeded
// (e.g. the account was upgraded, or the reset came earlier). Warnings stay.
func (s *Server) clearLimitAfterSuccess(nodeID, backend string) {
	if backend == "" {
		backend = "claude"
	}
	var raw string
	s.db.QueryRow(`SELECT backend_limits FROM nodes WHERE id=?`, nodeID).Scan(&raw)
	if l := parseLimits(raw)[backend]; l != nil && !l.Warning {
		s.setBackendLimit(nodeID, backend, nil)
	}
}

// runHitLimit: the run's session ran into a usage limit of its agent.
func (s *Server) runHitLimit(nodeID, backend, runID string) bool {
	if backend == "" {
		backend = "claude"
	}
	var raw string
	s.db.QueryRow(`SELECT backend_limits FROM nodes WHERE id=?`, nodeID).Scan(&raw)
	l := parseLimits(raw)[backend]
	return l != nil && !l.Warning && l.RunID == runID
}
