package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// consumerConfig is a consumer's list of servers, which feedsim serves so a
// test can take a scenario out of it and put it back.
//
// A consumer such as Watchdog can read its servers from a URL and re-read
// them on a schedule. Removing a server is then something the consumer has to
// handle while running, for example by closing what it still had open there,
// since no later response from that server can close it. A test can only
// reach that path if the list can change during a run, so feedsim serves it
// and leaves out every scenario whose current phase sets configured: false.
//
// The file is a JSON array of objects, one per server. feedsim doesn't
// interpret them, apart from oba_base_url, which says which scenario an entry
// belongs to, the same way a feed request picks its scenario by hostname. An
// entry without one, or whose hostname isn't a scenario, is always served.
type consumerConfig struct {
	entries []consumerEntry
}

type consumerEntry struct {
	raw      json.RawMessage
	scenario string
}

func loadConsumerConfig(path string, scenarios map[string]*Scenario) (*consumerConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseConsumerConfig(b, scenarios)
}

func parseConsumerConfig(b []byte, scenarios map[string]*Scenario) (*consumerConfig, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("consumer configuration must be a JSON array: %w", err)
	}
	cfg := &consumerConfig{}
	for i, r := range raw {
		var e struct {
			BaseURL string `json:"oba_base_url"`
		}
		if err := json.Unmarshal(r, &e); err != nil {
			return nil, fmt.Errorf("consumer configuration entry %d must be an object: %w", i, err)
		}
		entry := consumerEntry{raw: r}
		if u, err := url.Parse(e.BaseURL); err == nil && e.BaseURL != "" {
			name, _, _ := strings.Cut(u.Hostname(), ".")
			if _, ok := scenarios[name]; ok {
				entry.scenario = name
			}
		}
		cfg.entries = append(cfg.entries, entry)
	}
	return cfg, nil
}

// needsConsumerConfig names the first phase that only works with a consumer
// configuration, or returns "" when none does. Without the configuration, a
// phase that sets configured: false would change nothing, and one that
// requires consumer_config would wait forever.
func needsConsumerConfig(scenarios map[string]*Scenario) string {
	for _, name := range sortedNames(scenarios) {
		for _, p := range scenarios[name].Phases {
			if !p.configured() {
				return fmt.Sprintf("scenario %s, phase %s sets configured: false", name, p.Name)
			}
			for _, r := range p.Requires {
				if r == resConsumerConfig {
					return fmt.Sprintf("scenario %s, phase %s requires %s", name, p.Name, resConsumerConfig)
				}
			}
		}
	}
	return ""
}

// serveConsumerConfig serves the consumer configuration without the
// scenarios whose current phase sets configured: false.
//
// The file describes every scenario at once, so the request is recorded for
// each scenario's current activation, against the activation its entry was
// built from, as a feed request is. A test waiting for a scenario to leave
// the configuration can then wait for consumer_config in the phase that
// removes it.
func (sim *Simulator) serveConsumerConfig(w http.ResponseWriter, r *http.Request) {
	if sim.consumer == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "feedsim was started without -consumer-config"})
		return
	}
	type served struct {
		s   *Scenario
		act *activation
	}
	var acts []served
	configured := map[string]bool{}
	for _, name := range sortedNames(sim.scenarios) {
		s := sim.scenarios[name]
		phase, act := sim.begin(s, resConsumerConfig)
		acts = append(acts, served{s, act})
		configured[name] = phase.configured()
	}
	out := []json.RawMessage{}
	for _, e := range sim.consumer.entries {
		if e.scenario == "" || configured[e.scenario] {
			out = append(out, e.raw)
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	tw := &trackingWriter{ResponseWriter: w}
	if err != nil {
		http.Error(tw, err.Error(), http.StatusInternalServerError)
	} else {
		tw.Header().Set("Content-Type", "application/json")
		tw.Write(b)
	}
	o := tw.outcome(err)
	for _, a := range acts {
		sim.record(a.s, a.act, resConsumerConfig, o)
	}
}
