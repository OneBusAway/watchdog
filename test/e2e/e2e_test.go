//go:build e2e

// Package e2e drives the running test stack (test/e2e/docker-compose.yml):
// it switches feedsim scenarios between phases and checks what Watchdog's
// investigation API returns against the expectations in cases/*.yaml.
//
//	make e2e            # start the stack, run every case
//	cd test/e2e && go test -tags=e2e -count=1 -v -run 'TestCases/vehicle'
//
// Run go test without a package argument, as above: in package list mode it
// hides the list of slow checks the suite prints when every case passes.
package e2e

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	// IndependentSteps keeps the case going after a failing step. It is for
	// a case whose steps don't build on each other, such as api-basics,
	// where each step checks another part of the API against the same
	// phase, so one failure shouldn't hide whether the rest works.
	IndependentSteps bool `yaml:"independent_steps"`
	// RunsAlone runs the case's scenario on its own, before the scenarios
	// that run in parallel. It is for a case with a phase that makes every
	// collection cycle run into its deadline. Such a cycle doesn't advance the
	// completed-collection gauge, and the gauge covers every server, so while
	// the phase is active, the other cases couldn't see their own collections
	// complete; see waitCompleted. #588 makes the wait per server, and then
	// this is no longer needed.
	RunsAlone bool   `yaml:"runs_alone"`
	Steps     []Step `yaml:"steps"`
	file      string
}

type Step struct {
	Name  string `yaml:"name"`
	Phase string `yaml:"phase"`
	// CollectWithin is how long the step waits for Watchdog to fetch the
	// phase before its checks run; see waitCollected. The default is
	// defaultCollectWithin.
	CollectWithin string `yaml:"collect_within"`
	// ClientGaveUp lists resources whose requests Watchdog must have
	// abandoned during an injected delay. feedsim counts a client giving up
	// as served, the same as a slow success, so without this a delay longer
	// than Watchdog's timeout can't be told from one it waited out.
	ClientGaveUp []string `yaml:"client_gave_up"`
	// SkipCompletedCollection runs the checks once Watchdog has fetched the
	// phase, without waiting for a collection to complete after it; see
	// waitCompleted. It is for a phase that makes every collection cycle run
	// into its deadline, which never advances the gauge the wait reads. The
	// case should say what shows Watchdog processed the phase instead.
	SkipCompletedCollection bool    `yaml:"skip_completed_collection"`
	Checks                  []Check `yaml:"checks"`
}

type Check struct {
	Name string `yaml:"name"`
	Get  string `yaml:"get"`
	// Auth is "token" (default), "none" or "wrong".
	Auth string `yaml:"auth"`
	// Within is the processing timeout: how long the check may retry, once
	// Watchdog has fetched the step's phase, for Watchdog to process the data
	// into the expected result. The default is defaultWithin.
	Within string `yaml:"within"`
	// StaysForCollections, once the check passes, repeats it after each of
	// Watchdog's next collections, this many of them, and fails if the
	// result changes; see stays. It is for a state that must last, such as
	// a healthy phase with no open episodes, where one passing check could
	// come just before an episode opens.
	StaysForCollections int               `yaml:"stays_for_collections"`
	Expect              Expect            `yaml:"expect"`
	Save                map[string]string `yaml:"save"`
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
//
// A scenario with a case that sets runs_alone runs on its own instead. Its
// subtest doesn't call t.Parallel, so it runs to the end before any of the
// parallel subtests start: those wait until TestCases itself returns.
func TestCases(t *testing.T) {
	waitReady(t)
	byScenario := map[string][]*Case{}
	alone := map[string]bool{}
	for _, c := range loadCases(t) {
		byScenario[c.Scenario] = append(byScenario[c.Scenario], c)
		if c.RunsAlone {
			alone[c.Scenario] = true
		}
	}
	names := make([]string, 0, len(byScenario))
	for n := range byScenario {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, scenario := range names {
		cases := byScenario[scenario]
		t.Run(scenario, func(t *testing.T) {
			if !alone[scenario] {
				t.Parallel()
			}
			for _, c := range cases {
				t.Run(c.file, func(t *testing.T) { runCase(t, c) })
			}
		})
	}
}

// httpClient makes every request the runner sends to Watchdog and to feedsim,
// apart from the long polls in waitCollected. Without a timeout, a server that
// accepts a request and never answers would hang the suite until go test's own
// timeout, with no hint of which request stalled. With one, the request fails
// with an error that names it.
var httpClient = &http.Client{Timeout: requestTimeout}

func waitReady(t *testing.T) {
	deadline := time.Now().Add(90 * time.Second)
	for {
		res, err := httpClient.Get(*watchdogURL + "/v1/healthcheck")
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

	// collection describes how the current step's collection went, for the
	// failure message of a processing timeout.
	collection string

	// activations counts the phase activations this case started, to give
	// each one its own ID.
	activations int
	// unsaved maps a variable to the failed check that should have saved it.
	// A check that uses one of these can only fail as a side effect of that
	// failure, so it is skipped instead of adding noise to the report.
	unsaved map[string]string
	skipped []string
	notRun  []string
	// activation is the activation the current step switched to, or empty
	// when the step doesn't switch phase.
	activation string
	// stepFailed is set once a step fails, so a case with independent_steps
	// still gets the cleanup although it didn't stop.
	stepFailed bool
	// controlFailed is set when feedsim rejects a scenario control request
	// (e.g. an invalid phase name). Even pending cases must fail hard on it.
	controlFailed bool
}

// runID keeps the activation IDs of different runs apart, since feedsim
// keeps running between them.
var runID = strconv.FormatInt(time.Now().UnixNano(), 36)

func runCase(t *testing.T, c *Case) {
	r := &runner{t: t, c: c, vars: map[string]string{}, unsaved: map[string]string{}}
	r.execute()
	skipMsg, failMsg := r.outcome()
	switch {
	case failMsg != "":
		t.Error(failMsg)
	case skipMsg != "":
		t.Skip(skipMsg)
	}
}

func (r *runner) execute() {
	start := time.Now().UTC().Add(-time.Second)
	r.vars["case_start"] = start.Format(time.RFC3339)
	r.vars["scenario"] = r.c.Scenario
	r.vars["base_url"] = "http://" + r.c.Scenario + "." + *feedHost

	// Nothing has been checked yet, so there are no failures to lose.
	if err := r.control("reset", "", r.newActivationID("reset")); err != nil {
		r.t.Fatal(err)
	}
	r.resolveIDs()

	for i, step := range r.c.Steps {
		label := stepLabel(i, step)
		// A step that switches phase waits until Watchdog has fetched the
		// new phase's data, then until it has completed a collection after
		// that, before checking anything. Without this, a check could pass on
		// the previous phase's data, and the case could move on before
		// Watchdog ever saw the phase or processed it.
		r.collection = "this step doesn't switch phase, so nothing waited for a collection"
		r.activation = ""
		collectWithin, err := parseCollectWithin(step)
		if err != nil {
			r.fail = append(r.fail, label+": "+err.Error())
			if r.failStep(i, label+": every check, because collect_within is invalid") {
				continue
			}
			break
		}
		if step.Phase != "" {
			id := r.newActivationID(label)
			// A feedsim error stops the case even with independent_steps:
			// the next steps need feedsim too. It is recorded as a failure
			// rather than ending the test, so the case's report still shows
			// what failed before it.
			if err := r.control("phase", step.Phase, id); err != nil {
				r.fail = append(r.fail, label+": "+err.Error())
				r.stepFailed = true
				r.controlFailed = true
				r.stopAfter(i, label+": every check, because feedsim didn't switch the phase")
				break
			}
			r.activation = id
			servedAt, ok := r.waitCollected(label, id, collectWithin)
			if !ok {
				if r.failStep(i, label+": every check, because Watchdog didn't fetch the phase") {
					continue
				}
				break
			}
			if !r.checkGaveUp(label, id, step.ClientGaveUp) {
				if r.failStep(i, label+": every check, because Watchdog didn't give up on the slow response") {
					continue
				}
				break
			}
			if !step.SkipCompletedCollection && !r.waitCompleted(label, servedAt, defaultCompletedWithin) {
				if r.failStep(i, label+": every check, because Watchdog didn't complete a collection after fetching the phase") {
					continue
				}
				break
			}
		}
		r.vars["now"] = time.Now().UTC().Format(time.RFC3339)
		r.vars["hour_ago"] = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		r.vars["hour_ahead"] = time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		failed := len(r.fail)
		for j, check := range step.Checks {
			name := check.Name
			if name == "" {
				name = fmt.Sprintf("check%d", j+1)
			}
			r.runCheck(label, name, check)
		}
		if len(r.fail) > failed && !r.failStep(i, "") {
			break
		}
	}

	if len(r.notRun) > 0 || (r.c.IndependentSteps && r.stepFailed) {
		r.cleanUp()
	}
}

func (r *runner) outcome() (skipMsg, failMsg string) {
	report := r.report()
	switch {
	case r.controlFailed:
		return "", fmt.Sprintf("%d failure(s):\n%s", len(r.fail), report)
	case r.c.Pending != "" && len(r.fail) > 0:
		return fmt.Sprintf("pending %s; %d failure(s) as expected:\n%s", r.c.Pending, len(r.fail), report), ""
	case r.c.Pending != "":
		return "", fmt.Sprintf("case is marked pending %s but every check passed; remove the pending marker", r.c.Pending)
	case len(r.fail) > 0:
		return "", fmt.Sprintf("%d failure(s):\n%s", len(r.fail), report)
	}
	return "", ""
}

// checkGaveUp fails for each resource whose last request feedsim didn't see
// the client abandon. Its status says "gave up" in last_error only when the
// request ended with the client closing the connection during the delay; a
// request Watchdog waited out has no error. It returns false if any failed.
func (r *runner) checkGaveUp(label, id string, resources []string) bool {
	if len(resources) == 0 {
		return true
	}
	label += " / client gave up"
	st, ok := r.requestStatus(label, id, -1, 0)
	if !ok {
		return false
	}
	good := true
	for _, name := range resources {
		res, found := st.Resources[name]
		if !found || !strings.Contains(res.LastError, "gave up") {
			r.fail = append(r.fail, fmt.Sprintf("%s: Watchdog didn't give up on %s\n  feedsim saw %d request(s), last status %d, last error %q\n  The response arrived after the delay, so Watchdog's request timeout is longer than the phase's delay.",
				label, name, res.Requests, res.LastStatus, res.LastError))
			good = false
			continue
		}
		r.t.Logf("ok   %s  %s: Watchdog gave up during the delay", label, name)
	}
	return good
}

// parseCollectWithin returns the step's collection timeout. A collect_within
// on a step without phase is an error rather than being ignored: such a step
// doesn't wait for a collection, so the value would have no effect, and the
// case author most likely meant to put it on another step.
//
// It rejects client_gave_up and skip_completed_collection on such a step for
// the same reason.
func parseCollectWithin(step Step) (time.Duration, error) {
	if step.Phase == "" && len(step.ClientGaveUp) > 0 {
		return 0, fmt.Errorf("client_gave_up has no effect, because the step doesn't switch phase")
	}
	if step.Phase == "" && step.SkipCompletedCollection {
		return 0, fmt.Errorf("skip_completed_collection has no effect, because the step doesn't switch phase")
	}
	if step.CollectWithin == "" {
		return defaultCollectWithin, nil
	}
	if step.Phase == "" {
		return 0, fmt.Errorf("collect_within %q has no effect, because the step doesn't switch phase", step.CollectWithin)
	}
	d, err := time.ParseDuration(step.CollectWithin)
	if err != nil {
		return 0, fmt.Errorf("bad collect_within: %w", err)
	}
	return d, nil
}

// cleanUp puts the scenario back in its first phase after the case stopped
// early, and waits until Watchdog has processed it.
//
// A case that stops early leaves its scenario in whatever phase it reached,
// with the episodes that phase opened still open. The next case on the
// scenario, in this run or the next, would then see those episodes close
// during its own time window, and fail on counts that aren't its own. A case
// that runs to the end doesn't need this, since its last phase recovers.
//
// It waits for two collections. The first proves Watchdog fetched the first
// phase's data, but not that it has processed it. Watchdog doesn't start a
// collection before the last one has finished, so once the second one has
// fetched, the first has closed whatever it was going to close.
//
// Each wait gets the case's longest collection timeout. A phase that needs
// longer than the default to be fetched, such as one that takes the scenario
// out of Watchdog's configuration, can take as long to undo.
func (r *runner) cleanUp() {
	timeout := defaultCollectWithin
	for _, step := range r.c.Steps {
		if d, err := parseCollectWithin(step); err == nil && d > timeout {
			timeout = d
		}
	}
	for i := 1; i <= 2; i++ {
		label := fmt.Sprintf("cleanup %d of 2", i)
		id := r.newActivationID(label)
		if err := r.control("reset", "", id); err != nil {
			r.t.Errorf("the scenario may still be in a faulty phase for the next case:\n%s: %v", label, err)
			return
		}
		if _, ok := r.waitCollected(label, id, timeout); !ok {
			// Report it even for a pending case, since it can make the
			// next case fail.
			msg := r.fail[len(r.fail)-1]
			r.fail = r.fail[:len(r.fail)-1]
			r.t.Errorf("the scenario may still be in a faulty phase for the next case:\n%s", msg)
			return
		}
	}
}

func stepLabel(i int, step Step) string {
	if step.Name != "" {
		return step.Name
	}
	return fmt.Sprintf("step%d-%s", i+1, step.Phase)
}

// failStep handles step i failing, and reports whether the case goes on to
// the next step. why, when set, describes what was not run in step i itself.
//
// Later steps usually build on earlier ones, through saved values and because
// a recovered phase checks what the faulty phase opened. After a failure they
// could only fail as side effects, so the case stops, unless it sets
// independent_steps. Checks that use a value a failed check should have saved
// are still skipped then; see failedDependency.
func (r *runner) failStep(i int, why string) bool {
	r.stepFailed = true
	if r.c.IndependentSteps {
		if why != "" {
			r.notRun = append(r.notRun, why)
			label := stepLabel(i, r.c.Steps[i])
			for _, check := range r.c.Steps[i].Checks {
				r.markUnsaved(check, label)
			}
		}
		return true
	}
	r.stopAfter(i, why)
	return false
}

// stopAfter records that the case stops at step i. why, when set, describes
// what was not run in step i itself.
func (r *runner) stopAfter(i int, why string) {
	if why != "" {
		r.notRun = append(r.notRun, why)
	}
	for j, step := range r.c.Steps[i+1:] {
		r.notRun = append(r.notRun, stepLabel(i+1+j, step))
	}
}

// report lists the failures, then what was skipped or not run because of
// them, so the real failure is the first thing to read.
func (r *runner) report() string {
	out := strings.Join(r.fail, "\n\n")
	if len(r.skipped) > 0 {
		out += "\n\nSkipped, because they depend on a failed check:\n  - " + strings.Join(r.skipped, "\n  - ")
	}
	if len(r.notRun) > 0 {
		out += "\n\nNot run, because of an earlier failure:\n  - " + strings.Join(r.notRun, "\n  - ")
	}
	return out
}

func (r *runner) newActivationID(label string) string {
	r.activations++
	return fmt.Sprintf("e2e-%s-%s-%d-%s", runID, r.c.file, r.activations, slug(label))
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

// control resets the scenario or switches its phase, as a new activation
// named id, so the case can later ask feedsim about that exact activation.
//
// It returns an error rather than ending the test, so a case that fails to
// reach feedsim in the middle still reports the failures it collected before.
func (r *runner) control(action, phase, id string) error {
	u := *feedsimURL + "/_sim/scenarios/" + r.c.Scenario + "/" + action
	req := map[string]string{"activation_id": id}
	if phase != "" {
		req["phase"] = phase
	}
	body, _ := json.Marshal(req)
	what := "feedsim " + action
	if phase != "" {
		what += " " + phase
	}
	res, err := httpClient.Post(u, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		return fmt.Errorf("%s: %d %s", what, res.StatusCode, truncate(b, 300))
	}
	return nil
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
	res, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, []byte(err.Error())
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, b
}

func (r *runner) runCheck(step, name string, c Check) {
	label := step + " / " + name
	if dep := r.failedDependency(c); dep != "" {
		r.skipped = append(r.skipped, label+": "+dep)
		r.t.Logf("skip %s: %s", label, dep)
		r.markUnsaved(c, r.unsaved[firstVar(dep)])
		return
	}
	path, err := r.expand(c.Get)
	if err != nil {
		r.fail = append(r.fail, label+": "+err.Error())
		return
	}
	within := defaultWithin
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

	// When the processing timeout runs out, the check gets one extension of
	// the same length, with the phase still active. A completed collection
	// shows that Watchdog processed what it collected, but not work Watchdog
	// does outside the collection cycle, such as downloading a static bundle,
	// and a step can skip that wait. So a fixed timeout still can't always
	// tell a slow machine from a missing result. The extension lets a slow run pass,
	// and reporting the check as slow keeps a regression that makes Watchdog
	// slower from hiding. Pending cases are expected to fail, so they don't
	// get one.
	//
	// A response with the wrong status doesn't get one either. The API's
	// status depends on the request (its token, its parameters, whether the
	// record exists), not on how far Watchdog has processed the phase, so
	// waiting longer won't change it, and the failure says so instead of
	// calling it a processing timeout.
	start := time.Now()
	deadline := start.Add(within)
	extended := false
	var problems []string
	var status int
	var body []byte
	for {
		var header http.Header
		status, header, body = r.get(path, c.Auth)
		problems = evaluate(want, status, header, body, expect)
		if len(problems) == 0 {
			break
		}
		if time.Now().After(deadline) {
			if extended || r.c.Pending != "" || status != want {
				break
			}
			extended = true
			deadline = deadline.Add(within)
			r.t.Logf("slow %s: not there after %s, waiting %s more", label, within, within)
		}
		time.Sleep(time.Second)
	}
	r.saveResponse(step, name, path, status, body)
	if len(problems) > 0 {
		r.markUnsaved(c, label)
		if status == 0 {
			r.fail = append(r.fail, fmt.Sprintf("%s: no response\n  the last request got no answer from Watchdog: %s\n  GET %s",
				label, truncate(body, 300), path))
			return
		}
		if status != want {
			r.fail = append(r.fail, fmt.Sprintf("%s: wrong status\n  the API answered %d, not %d, until the check gave up after %s\n  GET %s\n  - %s\n  response: %s",
				label, status, want, within, path, strings.Join(problems, "\n  - "), truncate(body, 800)))
			return
		}
		waited := within.String()
		if extended {
			waited = fmt.Sprintf("%s, then %s more", within, within)
		}
		r.fail = append(r.fail, fmt.Sprintf("%s: processing timeout\n  %s, but the expected result didn't appear (waited %s)\n  GET %s\n  - %s\n  response: %s",
			label, r.collection, waited, path, strings.Join(problems, "\n  - "), truncate(body, 800)))
		return
	}
	if extended {
		took := time.Since(start).Round(time.Second)
		r.t.Logf("slow %s  GET %s passed after %s, beyond its %s timeout", label, path, took, within)
		recordSlow(fmt.Sprintf("%s / %s: passed after %s, beyond its %s timeout", r.c.file, label, took, within))
	} else {
		r.t.Logf("ok   %s  GET %s", label, path)
	}
	if c.StaysForCollections > 0 && !r.stays(label, path, c.Auth, want, expect, c.StaysForCollections) {
		r.markUnsaved(c, label)
		return
	}

	var doc any
	json.Unmarshal(body, &doc)
	for k, p := range c.Save {
		v, ok := lookup(doc, p)
		if !ok {
			r.fail = append(r.fail, fmt.Sprintf("%s: save %s: nothing at %s", label, k, p))
			r.unsaved[k] = label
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
	// get returns status 0 and the error as the body when no response came
	// back at all, for example when the request timed out.
	if status == 0 {
		return []string{"no response: " + string(body)}
	}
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

// failedDependency reports which variable a check uses that a failed check
// should have saved, or "" when it depends on nothing that failed.
func (r *runner) failedDependency(c Check) string {
	text := c.Get + fmt.Sprintf("%v", c.Expect)
	for _, m := range varPattern.FindAllStringSubmatch(text, -1) {
		if from, ok := r.unsaved[m[1]]; ok {
			return fmt.Sprintf("{%s} was not saved, because %q failed", m[1], from)
		}
	}
	return ""
}

// markUnsaved records that a check didn't save its values, because it failed
// or was skipped, so checks that use them are skipped in turn. from is the
// check that failed first.
func (r *runner) markUnsaved(c Check, from string) {
	for k := range c.Save {
		r.unsaved[k] = from
	}
}

// firstVar returns the first variable name in s.
func firstVar(s string) string {
	if m := varPattern.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// Timeouts. The first two are the defaults for the two stages of a step.
// Watchdog collects every 5 seconds in this stack, so both leave room for a
// few slow collections.
const (
	// defaultCollectWithin is how long a step waits for Watchdog to fetch the
	// phase it activated. A step overrides it with collect_within. It is
	// never extended: a resource Watchdog hasn't fetched by then points at a
	// problem with fetching, not at a slow machine.
	defaultCollectWithin = 30 * time.Second
	// defaultCompletedWithin is how long a step waits, once Watchdog has
	// fetched the phase, for a collection that completed after the fetch; see
	// waitCompleted. A cycle's deadline is twice the 5-second interval, so the
	// cycle that fetched the phase ends within 10 seconds, and the next one
	// starts within 5 seconds and ends within 10 more. Unlike the processing
	// timeout, this doesn't depend on how fast the machine is, so it is never
	// extended.
	defaultCompletedWithin = 30 * time.Second
	// defaultWithin is how long a check waits for Watchdog to process the
	// data once collection is done. A check overrides it with within.
	defaultWithin = 30 * time.Second
	// requestTimeout bounds every request the runner sends, apart from the
	// long polls. Watchdog and feedsim answer in milliseconds on a healthy
	// stack, so a request that takes longer than this has stalled.
	requestTimeout = 10 * time.Second
	// pollWait is the longest feedsim holds one long poll of the requests
	// status in waitCollected.
	pollWait = 10 * time.Second
)

// collectionStatus is the part of feedsim's requests status the runner uses.
type collectionStatus struct {
	Version   int      `json:"version"`
	Requires  []string `json:"requires"`
	Complete  bool     `json:"complete"`
	Resources map[string]struct {
		State      string `json:"state"`
		Requests   int    `json:"requests"`
		LastStatus int    `json:"last_status"`
		LastError  string `json:"last_error"`
		// LastAt is when feedsim finished answering the resource's latest
		// request.
		LastAt time.Time `json:"last_at"`
	} `json:"resources"`
}

// servedAt is when feedsim served the last of the phase's required resources:
// the latest LastAt among them. A resource fetched again since then only moves
// it later, which makes waitCompleted wait for a later cycle, never an earlier
// one.
func servedAt(st collectionStatus) time.Time {
	var at time.Time
	for _, name := range st.Requires {
		if t := st.Resources[name].LastAt; t.After(at) {
			at = t
		}
	}
	return at
}

// waitCollected waits until feedsim reports that Watchdog has been served
// every resource the activation's phase requires. It long-polls feedsim's
// requests status, so it learns about each request as soon as it is served
// instead of asking on an interval. A served response proves Watchdog received
// the data, not that it processed it; waitCompleted waits for that.
//
// It returns when feedsim served the last required resource; see servedAt.
func (r *runner) waitCollected(step, id string, timeout time.Duration) (time.Time, bool) {
	start := time.Now()
	deadline := start.Add(timeout)
	label := step + " / collection"
	version := -1
	for {
		st, ok := r.requestStatus(label, id, version, time.Until(deadline))
		if !ok {
			return time.Time{}, false
		}
		if st.Complete {
			took := time.Since(start).Round(100 * time.Millisecond)
			r.collection = fmt.Sprintf("collection completed after %s (%s served)", took, strings.Join(st.Requires, ", "))
			r.t.Logf("ok   %s  %s served after %s", label, strings.Join(st.Requires, ", "), took)
			at := servedAt(st)
			if at.IsZero() {
				// Every served resource has a time, so this only happens
				// with a feedsim that doesn't report it. Now is later than
				// any serve, so it is still safe, only slower.
				at = time.Now()
			}
			return at, true
		}
		if time.Until(deadline) <= 0 {
			r.fail = append(r.fail, collectionFailure(label, id, timeout, st))
			return time.Time{}, false
		}
		version = st.Version
	}
}

// requestStatus asks feedsim for the activation's requests status. With a
// version of 0 or more, feedsim holds the request until the status moves past
// that version, or for wait, capped at pollWait. A failure is recorded under
// label.
func (r *runner) requestStatus(label, id string, version int, wait time.Duration) (collectionStatus, bool) {
	var st collectionStatus
	u := *feedsimURL + "/_sim/scenarios/" + r.c.Scenario + "/requests?activation_id=" + url.QueryEscape(id)
	if version >= 0 && wait > 0 {
		u += fmt.Sprintf("&version=%d&wait=%s", version, min(wait, pollWait).Round(time.Millisecond))
	}
	res, err := pollClient.Get(u)
	if err != nil {
		r.fail = append(r.fail, fmt.Sprintf("%s: feedsim: %v", label, err))
		return st, false
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusConflict:
		// Cases on one scenario run one at a time, so another activation
		// means something outside this case switched it.
		var cur struct {
			ActivationID string `json:"activation_id"`
		}
		json.Unmarshal(body, &cur)
		r.fail = append(r.fail, fmt.Sprintf("%s: activation %s was replaced by %s; something else switched scenario %s", label, id, cur.ActivationID, r.c.Scenario))
		return st, false
	default:
		r.fail = append(r.fail, fmt.Sprintf("%s: feedsim answered %d: %s", label, res.StatusCode, truncate(body, 300)))
		return st, false
	}
	if err := json.Unmarshal(body, &st); err != nil {
		r.fail = append(r.fail, fmt.Sprintf("%s: decoding feedsim's status: %v", label, err))
		return st, false
	}
	return st, true
}

// pollClient makes the long polls of feedsim's requests status. Each is held
// for at most pollWait, so it gets that much more time than httpClient.
var pollClient = &http.Client{Timeout: pollWait + requestTimeout}

// configResource is feedsim's resource for Watchdog's configuration, which
// the stack serves from feedsim; see the config-removal case.
const configResource = "consumer_config"

// fetches is how many times Watchdog has fetched the phase: the request count
// of the required resource it fetched least. One collection fetches every
// required resource once.
//
// Watchdog's configuration is left out when the phase requires feeds too.
// Watchdog re-reads it once a minute, not on every collection, so counting it
// would make a collection look twelve times slower than it is.
func fetches(st collectionStatus) int {
	n := -1
	for _, name := range st.Requires {
		if name == configResource && len(st.Requires) > 1 {
			continue
		}
		if c := st.Resources[name].Requests; n < 0 || c < n {
			n = c
		}
	}
	return max(n, 0)
}

// stays repeats a check that has just passed after each of Watchdog's next n
// collections, and fails if it stops passing. It reads feedsim's request
// counts for the step's activation to know when a collection has happened.
//
// A check sees a collection's result only once Watchdog has processed it, and
// a fetch only proves the collection started. Watchdog doesn't start a
// collection before the last one has finished, so the wait ends at the
// (n+1)th fetch after the check passed: by then the nth collection has been
// processed, and the check runs once more on its result.
func (r *runner) stays(label, path, auth string, want int, expect Expect, n int) bool {
	if r.activation == "" {
		r.fail = append(r.fail, label+": stays_for_collections needs a step that switches phase, since it counts the collections of that phase")
		return false
	}
	timeout := time.Duration(n+1) * defaultCollectWithin
	deadline := time.Now().Add(timeout)
	st, ok := r.requestStatus(label, r.activation, -1, 0)
	if !ok {
		return false
	}
	start := fetches(st)
	for done := 0; done < n+1; {
		if time.Until(deadline) <= 0 {
			r.fail = append(r.fail, fmt.Sprintf("%s: Watchdog fetched the phase only %d more time(s) within %s, so the check couldn't be repeated after %d collections", label, done, timeout, n))
			return false
		}
		next, ok := r.requestStatus(label, r.activation, st.Version, time.Until(deadline))
		if !ok {
			return false
		}
		st = next
		if fetches(st)-start == done {
			continue
		}
		done = fetches(st) - start
		status, header, body := r.get(path, auth)
		if problems := evaluate(want, status, header, body, expect); len(problems) > 0 {
			r.fail = append(r.fail, fmt.Sprintf("%s: didn't stay\n  it passed, then failed after Watchdog fetched the phase %d more time(s)\n  GET %s\n  - %s\n  response: %s",
				label, done, path, strings.Join(problems, "\n  - "), truncate(body, 800)))
			return false
		}
	}
	r.t.Logf("ok   %s  still passing after %d more collection(s)", label, n)
	return true
}

// collectionFailure says which required resources Watchdog didn't fetch, and
// what feedsim answered for the ones that failed.
func collectionFailure(label, id string, timeout time.Duration, st collectionStatus) string {
	var lines []string
	for _, name := range st.Requires {
		res := st.Resources[name]
		line := fmt.Sprintf("%s: %s", name, res.State)
		if res.Requests > 0 && res.State != "served" {
			line += fmt.Sprintf(" (%d request(s), last status %d: %s)", res.Requests, res.LastStatus, res.LastError)
		}
		lines = append(lines, line)
	}
	return fmt.Sprintf("%s: collection timeout\n  Watchdog didn't fetch the phase within %s (activation %s)\n  - %s",
		label, timeout, id, strings.Join(lines, "\n  - "))
}

// slowChecks collects the checks that passed only after their extension,
// across every case, for the summary at the end of the run.
var slowChecks struct {
	sync.Mutex
	list []string
}

func recordSlow(line string) {
	slowChecks.Lock()
	defer slowChecks.Unlock()
	slowChecks.list = append(slowChecks.list, line)
}

// TestMain prints the slow checks once every case has run. It prints to
// standard output instead of the test log, because go test hides the log of a
// test that passes. Run in local directory mode, without a package argument as
// make e2e does, go test shows standard output even when everything passes.
func TestMain(m *testing.M) {
	code := m.Run()
	slowChecks.Lock()
	list := slowChecks.list
	slowChecks.Unlock()
	if len(list) > 0 {
		sort.Strings(list)
		fmt.Printf("\n%d check(s) passed only after their processing timeout was extended:\n  - %s\n", len(list), strings.Join(list, "\n  - "))
	}
	os.Exit(code)
}

func TestFailStep_IndependentStepsMarksSaveKeysUnsaved(t *testing.T) {
	c := &Case{
		Name:             "independent-unsaved",
		Scenario:         "test",
		IndependentSteps: true,
		Steps: []Step{
			{
				Name:          "broken-step",
				CollectWithin: "not-a-duration",
				Checks: []Check{
					{
						Name: "save-check",
						Get:  "/v1/items",
						Save: map[string]string{"saved_id": "$.items[0].id"},
					},
				},
			},
			{
				Name: "later-step",
				Checks: []Check{
					{
						Name: "dependent-check",
						Get:  "/v1/items/{saved_id}",
					},
				},
			},
		},
	}
	r := &runner{t: t, c: c, vars: map[string]string{}, unsaved: map[string]string{}}
	if !r.failStep(0, "broken-step: every check, because collect_within is invalid") {
		t.Fatal("failStep returned false with independent_steps=true")
	}
	if got := r.unsaved["saved_id"]; got != "broken-step" {
		t.Fatalf("unsaved[saved_id] = %q, want %q", got, "broken-step")
	}
	r.runCheck("later-step", "dependent-check", c.Steps[1].Checks[0])
	if len(r.fail) != 0 {
		t.Fatalf("expected dependent check to be skipped rather than fail, got failures: %v", r.fail)
	}
	if len(r.skipped) != 1 {
		t.Fatalf("expected 1 skipped check, got %d: %v", len(r.skipped), r.skipped)
	}
}

func TestRunCase_PendingControlErrorFailsHard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasPrefix(req.URL.Path, "/v1/servers/") && strings.HasSuffix(req.URL.Path, "/agencies"):
			_, _ = w.Write([]byte(`{"items":[{"agency_id":1}]}`))
		case req.URL.Path == "/v1/servers":
			_, _ = w.Write([]byte(`{"items":[{"server_id":1}]}`))
		case req.URL.Path == "/_sim/scenarios/test/reset":
			w.WriteHeader(http.StatusOK)
		case req.URL.Path == "/_sim/scenarios/test/phase":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`unknown phase "typo"`))
		case req.URL.Path == "/_sim/scenarios/test/requests":
			_, _ = w.Write([]byte(`{"complete":true,"requires":["gtfs"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origFeedsim, origWatchdog := *feedsimURL, *watchdogURL
	*feedsimURL, *watchdogURL = srv.URL, srv.URL
	t.Cleanup(func() {
		*feedsimURL, *watchdogURL = origFeedsim, origWatchdog
	})

	c := &Case{
		Name:     "pending-control-error",
		Scenario: "test",
		Pending:  "https://github.com/OneBusAway/watchdog/issues/157",
		Steps: []Step{
			{Name: "bad-phase", Phase: "typo"},
		},
	}
	r := &runner{t: t, c: c, vars: map[string]string{}, unsaved: map[string]string{}}
	r.execute()
	skipMsg, failMsg := r.outcome()
	if skipMsg != "" {
		t.Fatalf("expected hard failure on feedsim control error in pending case, got skip: %s", skipMsg)
	}
	if !strings.Contains(failMsg, "feedsim phase typo: 400") {
		t.Fatalf("expected feedsim phase 400 error in failure message, got: %s", failMsg)
	}
}
