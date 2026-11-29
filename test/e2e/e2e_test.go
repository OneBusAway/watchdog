//go:build e2e

// Package e2e drives the running test stack (test/e2e/docker-compose.yml):
// it switches feedsim scenarios between phases and checks what Watchdog's
// investigation API returns against the expectations in cases/*.yaml.
//
//	make e2e            # start the stack, run every case
//	go test -tags=e2e ./test/e2e/ -run 'TestCases/vehicle' -v
package e2e

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	watchdogURL = flag.String("e2e.watchdog", envOr("E2E_WATCHDOG_URL", "http://127.0.0.1:4100"), "Watchdog base URL")
	feedsimURL  = flag.String("e2e.feedsim", envOr("E2E_FEEDSIM_URL", "http://127.0.0.1:8090"), "feedsim base URL (control API)")
	token       = flag.String("e2e.token", envOr("E2E_TOKEN", "e2e-test-token"), "investigation API token")
	outDir      = flag.String("e2e.out", "out", "directory for the last response of every check; empty disables")
	// feedHost is how Watchdog reaches feedsim, so a scenario's base URL is
	// http://{scenario}.{feedHost}.
	feedHost = flag.String("e2e.feedhost", envOr("E2E_FEED_HOST", "sim:8080"), "host suffix Watchdog uses for scenarios")
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// Case is one cases/*.yaml file.
type Case struct {
	Name     string `yaml:"name"`
	Scenario string `yaml:"scenario"`
	// Pending names the issue that must land before this case can pass. The
	// case still runs; a failure is reported as a skip, a pass as an error
	// so the marker is removed.
	Pending string `yaml:"pending"`
	Steps   []Step `yaml:"steps"`
	file    string
}

type Step struct {
	Name   string  `yaml:"name"`
	Phase  string  `yaml:"phase"`
	Checks []Check `yaml:"checks"`
}

type Check struct {
	Name string `yaml:"name"`
	Get  string `yaml:"get"`
	// Auth is "token" (default), "none" or "wrong".
	Auth string `yaml:"auth"`
	// Within is how long the check may retry before it fails; Watchdog
	// records on its collection tick, so most checks wait for one.
	Within string            `yaml:"within"`
	Expect Expect            `yaml:"expect"`
	Save   map[string]string `yaml:"save"`
}

type Expect struct {
	Status  int               `yaml:"status"`
	Headers map[string]string `yaml:"headers"`
	Body    []Assertion       `yaml:"body"`
}

// Assertion checks the value at Path. Paths are dot-separated: items.0.status,
// or items[vehicle_id=V1].status to pick the first matching item.
type Assertion struct {
	Path        string         `yaml:"path"`
	Equals      any            `yaml:"equals"`
	Null        bool           `yaml:"null"`
	NotNull     bool           `yaml:"not_null"`
	Exists      *bool          `yaml:"exists"`
	Count       *int           `yaml:"count"`
	MinCount    *int           `yaml:"min_count"`
	Contains    map[string]any `yaml:"contains"`
	NotContains map[string]any `yaml:"not_contains"`
	Matches     string         `yaml:"matches"`
}

func loadCases(t *testing.T) []*Case {
	files, err := filepath.Glob("cases/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no cases found: %v", err)
	}
	var out []*Case
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c Case
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(&c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		c.file = strings.TrimSuffix(filepath.Base(f), ".yaml")
		if c.Name == "" {
			c.Name = c.file
		}
		out = append(out, &c)
	}
	return out
}

// TestCases runs every case. Cases on different scenarios run in parallel;
// cases that share a scenario run one after another, since they share its
// phase.
func TestCases(t *testing.T) {
	waitReady(t)
	byScenario := map[string][]*Case{}
	for _, c := range loadCases(t) {
		byScenario[c.Scenario] = append(byScenario[c.Scenario], c)
	}
	names := make([]string, 0, len(byScenario))
	for n := range byScenario {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, scenario := range names {
		cases := byScenario[scenario]
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			for _, c := range cases {
				t.Run(c.file, func(t *testing.T) { runCase(t, c) })
			}
		})
	}
}

func waitReady(t *testing.T) {
	deadline := time.Now().Add(90 * time.Second)
	for {
		res, err := http.Get(*watchdogURL + "/v1/healthcheck")
		if err == nil {
			var h struct {
				Ready bool `json:"ready"`
			}
			json.NewDecoder(res.Body).Decode(&h)
			res.Body.Close()
			if h.Ready {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Watchdog at %s is not ready; start the stack with `make e2e-up`", *watchdogURL)
		}
		time.Sleep(time.Second)
	}
}

// runner holds one case's variables.
type runner struct {
	t    *testing.T
	c    *Case
	vars map[string]string
	fail []string
}

func runCase(t *testing.T, c *Case) {
	r := &runner{t: t, c: c, vars: map[string]string{}}
	start := time.Now().UTC().Add(-time.Second)
	r.vars["case_start"] = start.Format(time.RFC3339)
	r.vars["scenario"] = c.Scenario
	r.vars["base_url"] = "http://" + c.Scenario + "." + *feedHost

	r.control("reset", "")
	r.resolveIDs()

	for i, step := range c.Steps {
		label := step.Name
		if label == "" {
			label = fmt.Sprintf("step%d-%s", i+1, step.Phase)
		}
		if step.Phase != "" {
			r.control("phase", step.Phase)
		}
		r.vars["now"] = time.Now().UTC().Format(time.RFC3339)
		r.vars["hour_ago"] = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		r.vars["hour_ahead"] = time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		for j, check := range step.Checks {
			name := check.Name
			if name == "" {
				name = fmt.Sprintf("check%d", j+1)
			}
			r.runCheck(label, name, check)
		}
	}

	switch {
	case c.Pending != "" && len(r.fail) > 0:
		t.Skipf("pending %s; %d check(s) fail as expected:\n%s", c.Pending, len(r.fail), strings.Join(r.fail, "\n"))
	case c.Pending != "":
		t.Errorf("case is marked pending %s but every check passed; remove the pending marker", c.Pending)
	case len(r.fail) > 0:
		t.Errorf("%d check(s) failed:\n%s", len(r.fail), strings.Join(r.fail, "\n\n"))
	}
}

// resolveIDs looks up the scenario's server and agency IDs once Watchdog has
// recorded them, so cases can write {server_id} and {agency_id}.
func (r *runner) resolveIDs() {
	deadline := time.Now().Add(60 * time.Second)
	for {
		var servers struct {
			Items []struct {
				ServerID int `json:"server_id"`
			} `json:"items"`
		}
		status, _, body := r.get("/v1/servers?base_url="+url.QueryEscape(r.vars["base_url"]), "token")
		if status == 200 && json.Unmarshal(body, &servers) == nil && len(servers.Items) == 1 {
			r.vars["server_id"] = fmt.Sprint(servers.Items[0].ServerID)
			var agencies struct {
				Items []struct {
					AgencyID int `json:"agency_id"`
				} `json:"items"`
			}
			_, _, body := r.get("/v1/servers/"+r.vars["server_id"]+"/agencies", "token")
			if json.Unmarshal(body, &agencies) == nil && len(agencies.Items) > 0 {
				r.vars["agency_id"] = fmt.Sprint(agencies.Items[0].AgencyID)
				return
			}
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("Watchdog has not recorded server %s and its agency (last status %d: %s)", r.vars["base_url"], status, truncate(body, 300))
		}
		time.Sleep(time.Second)
	}
}

func (r *runner) control(action, phase string) {
	u := *feedsimURL + "/_sim/scenarios/" + r.c.Scenario + "/" + action
	var body io.Reader
	if phase != "" {
		body = strings.NewReader(`{"phase":"` + phase + `"}`)
	}
	res, err := http.Post(u, "application/json", body)
	if err != nil {
		r.t.Fatalf("feedsim %s: %v", action, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		r.t.Fatalf("feedsim %s %s: %d %s", action, phase, res.StatusCode, b)
	}
}

var varPattern = regexp.MustCompile(`\{([a-z_][a-z_0-9]*)\}`)

func (r *runner) expand(s string) (string, error) {
	var missing []string
	out := varPattern.ReplaceAllStringFunc(s, func(m string) string {
		k := m[1 : len(m)-1]
		v, ok := r.vars[k]
		if !ok {
			missing = append(missing, k)
			return m
		}
		return v
	})
	if len(missing) > 0 {
		return out, fmt.Errorf("unknown variable(s) %v", missing)
	}
	return out, nil
}

func (r *runner) get(path, auth string) (int, http.Header, []byte) {
	req, err := http.NewRequest(http.MethodGet, *watchdogURL+path, nil)
	if err != nil {
		return 0, nil, []byte(err.Error())
	}
	switch auth {
	case "", "token":
		req.Header.Set("Authorization", "Bearer "+*token)
	case "wrong":
		req.Header.Set("Authorization", "Bearer not-the-token")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, []byte(err.Error())
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, b
}

func (r *runner) runCheck(step, name string, c Check) {
	label := step + " / " + name
	path, err := r.expand(c.Get)
	if err != nil {
		r.fail = append(r.fail, label+": "+err.Error())
		return
	}
	within := 30 * time.Second
	if c.Within != "" {
		if within, err = time.ParseDuration(c.Within); err != nil {
			r.fail = append(r.fail, label+": bad within: "+err.Error())
			return
		}
	}
	want := c.Expect.Status
	if want == 0 {
		want = 200
	}

	expect, err := r.expandExpect(c.Expect)
	if err != nil {
		r.fail = append(r.fail, label+": "+err.Error())
		return
	}

	deadline := time.Now().Add(within)
	var problems []string
	var status int
	var body []byte
	for {
		var header http.Header
		status, header, body = r.get(path, c.Auth)
		problems = evaluate(want, status, header, body, expect)
		if len(problems) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	r.saveResponse(step, name, path, status, body)
	if len(problems) > 0 {
		r.fail = append(r.fail, fmt.Sprintf("%s\n  GET %s (waited %s)\n  - %s\n  response: %s",
			label, path, within, strings.Join(problems, "\n  - "), truncate(body, 800)))
		return
	}
	r.t.Logf("ok   %s  GET %s", label, path)

	var doc any
	json.Unmarshal(body, &doc)
	for k, p := range c.Save {
		v, ok := lookup(doc, p)
		if !ok {
			r.fail = append(r.fail, fmt.Sprintf("%s: save %s: nothing at %s", label, k, p))
			continue
		}
		r.vars[k] = fmt.Sprint(v)
		if f, ok := v.(float64); ok {
			r.vars[k] = fmt.Sprintf("%.0f", f)
		}
	}
}

// expandExpect fills variables into expected values. A value that is exactly
// one numeric variable, such as "{server_id}", becomes a number so it equals
// the JSON number in the response.
func (r *runner) expandExpect(e Expect) (Expect, error) {
	var firstErr error
	value := func(v any) any {
		s, ok := v.(string)
		if !ok {
			return v
		}
		out, err := r.expand(s)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if m := varPattern.FindStringSubmatch(s); m != nil && m[0] == s {
			var f float64
			if _, err := fmt.Sscanf(out, "%g", &f); err == nil && fmt.Sprintf("%.0f", f) == out {
				return f
			}
		}
		return out
	}
	out := e
	out.Body = make([]Assertion, len(e.Body))
	for i, a := range e.Body {
		a.Equals = value(a.Equals)
		if s, ok := value(a.Matches).(string); ok {
			a.Matches = s
		}
		for _, m := range []*map[string]any{&a.Contains, &a.NotContains} {
			if *m == nil {
				continue
			}
			copied := make(map[string]any, len(*m))
			for k, v := range *m {
				copied[k] = value(v)
			}
			*m = copied
		}
		out.Body[i] = a
	}
	return out, firstErr
}

func evaluate(want, status int, header http.Header, body []byte, e Expect) []string {
	var problems []string
	if status != want {
		problems = append(problems, fmt.Sprintf("status: want %d, got %d", want, status))
	}
	for k, v := range e.Headers {
		if got := header.Get(k); !strings.Contains(got, v) {
			problems = append(problems, fmt.Sprintf("header %s: want it to contain %q, got %q", k, v, got))
		}
	}
	if len(e.Body) == 0 {
		return problems
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return append(problems, "body is not JSON: "+err.Error())
	}
	for _, a := range e.Body {
		if p := a.check(doc); p != "" {
			problems = append(problems, p)
		}
	}
	return problems
}

func (a Assertion) check(doc any) string {
	v, found := lookup(doc, a.Path)
	where := a.Path
	if where == "" {
		where = "(root)"
	}
	if a.Exists != nil {
		if found != *a.Exists {
			return fmt.Sprintf("%s: want exists=%v", where, *a.Exists)
		}
		if !found {
			return ""
		}
	}
	if !found {
		return where + ": not present"
	}
	if a.Null && v != nil {
		return fmt.Sprintf("%s: want null, got %s", where, compact(v))
	}
	if a.NotNull && v == nil {
		return where + ": want a value, got null"
	}
	if a.Equals != nil && !sameJSON(a.Equals, v) {
		return fmt.Sprintf("%s: want %s, got %s", where, compact(a.Equals), compact(v))
	}
	if a.Matches != "" {
		re, err := regexp.Compile(a.Matches)
		if err != nil {
			return where + ": bad regexp: " + err.Error()
		}
		if !re.MatchString(fmt.Sprint(v)) {
			return fmt.Sprintf("%s: %s does not match /%s/", where, compact(v), a.Matches)
		}
	}
	list, isList := v.([]any)
	if a.Count != nil || a.MinCount != nil || a.Contains != nil || a.NotContains != nil {
		if !isList {
			return fmt.Sprintf("%s: want a list, got %s", where, compact(v))
		}
	}
	if a.Count != nil && len(list) != *a.Count {
		return fmt.Sprintf("%s: want %d item(s), got %d", where, *a.Count, len(list))
	}
	if a.MinCount != nil && len(list) < *a.MinCount {
		return fmt.Sprintf("%s: want at least %d item(s), got %d", where, *a.MinCount, len(list))
	}
	if a.Contains != nil && !anyMatches(list, a.Contains) {
		return fmt.Sprintf("%s: no item matches %s", where, compact(a.Contains))
	}
	if a.NotContains != nil && anyMatches(list, a.NotContains) {
		return fmt.Sprintf("%s: an item matches %s, want none", where, compact(a.NotContains))
	}
	return ""
}

func anyMatches(list []any, want map[string]any) bool {
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		all := true
		for k, w := range want {
			got, present := obj[k]
			if !present || !sameJSON(w, got) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// lookup walks a dot path: "items.0.status", "items[vehicle_id=V1].status",
// "links.self". An empty path is the document itself.
func lookup(doc any, path string) (any, bool) {
	cur := doc
	if path == "" {
		return cur, true
	}
	for _, seg := range strings.Split(path, ".") {
		name, filter := seg, ""
		if i := strings.IndexByte(seg, '['); i >= 0 && strings.HasSuffix(seg, "]") {
			name, filter = seg[:i], seg[i+1:len(seg)-1]
		}
		if name != "" {
			switch c := cur.(type) {
			case map[string]any:
				v, ok := c[name]
				if !ok {
					return nil, false
				}
				cur = v
			case []any:
				var idx int
				if _, err := fmt.Sscanf(name, "%d", &idx); err != nil || idx < 0 || idx >= len(c) {
					return nil, false
				}
				cur = c[idx]
			default:
				return nil, false
			}
		}
		if filter != "" {
			k, want, ok := strings.Cut(filter, "=")
			list, isList := cur.([]any)
			if !ok || !isList {
				return nil, false
			}
			var hit any
			for _, item := range list {
				if obj, ok := item.(map[string]any); ok && fmt.Sprint(obj[k]) == want {
					hit = item
					break
				}
			}
			if hit == nil {
				return nil, false
			}
			cur = hit
		}
	}
	return cur, true
}

func sameJSON(a, b any) bool {
	return compact(a) == compact(b)
}

func compact(v any) string {
	b, err := json.Marshal(normalize(v))
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// normalize turns YAML's map[string]any and ints into what encoding/json
// decodes, so expectations and responses compare equal.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, v := range x {
			m[k] = normalize(v)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = normalize(v)
		}
		return out
	case int:
		return float64(x)
	default:
		return v
	}
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func (r *runner) saveResponse(step, check, path string, status int, body []byte) {
	if *outDir == "" {
		return
	}
	dir := filepath.Join(*outDir, r.c.file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, body, "", "  ") != nil {
		pretty.Reset()
		pretty.Write(body)
	}
	name := slug(step + "--" + check)
	content := fmt.Sprintf("// GET %s\n// status %d\n%s\n", path, status, pretty.String())
	os.WriteFile(filepath.Join(dir, name+".json"), []byte(content), 0o644)
}

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	return strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(s), "-"), "-")
}
