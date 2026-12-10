package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Scenario describes one simulated agency: its static GTFS, its vehicles, and
// a timeline of phases that change what the feeds serve. A phase lists only
// what differs from the baseline, so each phase reads on its own.
type Scenario struct {
	Name        string    `yaml:"name"`
	Description string    `yaml:"description"`
	Agency      Agency    `yaml:"agency"`
	Stops       []Stop    `yaml:"stops"`
	Routes      []Route   `yaml:"routes"`
	Trips       []Trip    `yaml:"trips"`
	Vehicles    []Vehicle `yaml:"vehicles"`
	// Requires lists the resources a consumer must fetch in each phase before
	// a test checks it, so the test knows the consumer has seen the phase's
	// data. A phase can override it with its own list. See checkRequires.
	Requires []string `yaml:"requires"`
	Phases   []Phase  `yaml:"phases"`
}

type Agency struct {
	ID       string `yaml:"id"`
	Name     string `yaml:"name"`
	Timezone string `yaml:"timezone"`
	URL      string `yaml:"url"`
}

type Stop struct {
	ID   string  `yaml:"id"`
	Name string  `yaml:"name"`
	Lat  float64 `yaml:"lat"`
	Lon  float64 `yaml:"lon"`
}

type Route struct {
	ID        string `yaml:"id"`
	ShortName string `yaml:"short_name"`
	LongName  string `yaml:"long_name"`
	Type      int    `yaml:"type"`
}

// Trip runs once a day through Stops, starting at Start ("HH:MM", default
// 00:05) with Headway minutes between stops (default 5).
type Trip struct {
	ID      string   `yaml:"id"`
	Route   string   `yaml:"route"`
	Stops   []string `yaml:"stops"`
	Start   string   `yaml:"start"`
	Headway int      `yaml:"headway_minutes"`
}

// Vehicle is a vehicle in the baseline feed. Its state fields are the
// healthy values a phase can override.
type Vehicle struct {
	ID           string `yaml:"id"`
	Trip         string `yaml:"trip"`
	VehicleState `yaml:",inline"`
}

// VehicleState holds the fields a phase may change. Nil means "unchanged".
type VehicleState struct {
	Lat    *float64 `yaml:"lat,omitempty"`
	Lon    *float64 `yaml:"lon,omitempty"`
	Status *string  `yaml:"status,omitempty"` // INCOMING_AT, STOPPED_AT, IN_TRANSIT_TO
	Stop   *string  `yaml:"stop,omitempty"`
	// TimestampOffset shifts the vehicle's timestamp from now; "-10m" makes
	// it ten minutes old.
	TimestampOffset *Duration `yaml:"timestamp_offset,omitempty"`
	// NoPosition sends the vehicle without a position message.
	NoPosition *bool `yaml:"no_position,omitempty"`
	// Absent leaves the vehicle out of the feed.
	Absent *bool `yaml:"absent,omitempty"`
}

func (base VehicleState) merge(o VehicleState) VehicleState {
	if o.Lat != nil {
		base.Lat = o.Lat
	}
	if o.Lon != nil {
		base.Lon = o.Lon
	}
	if o.Status != nil {
		base.Status = o.Status
	}
	if o.Stop != nil {
		base.Stop = o.Stop
	}
	if o.TimestampOffset != nil {
		base.TimestampOffset = o.TimestampOffset
	}
	if o.NoPosition != nil {
		base.NoPosition = o.NoPosition
	}
	if o.Absent != nil {
		base.Absent = o.Absent
	}
	return base
}

// Phase is one step of the timeline.
type Phase struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// Hold auto-advances to the next phase after this long. Zero (the
	// default) keeps the phase until the control API changes it.
	Hold Duration `yaml:"hold"`
	// Requires overrides the scenario's list for this phase, for phases that
	// change a different resource from the rest, such as an outage of one
	// feed. After loading, it holds the list that applies to the phase.
	Requires []string                `yaml:"requires"`
	Vehicles map[string]VehicleState `yaml:"vehicles"`
	OBA      OBAState                `yaml:"oba"`
	Faults   Faults                  `yaml:"faults"`
	// Configured false leaves the scenario out of the consumer configuration
	// feedsim serves, as if it had been removed from the consumer's list of
	// servers; see consumerConfig. Nil means configured.
	Configured *bool `yaml:"configured"`
	// StaticStops are stops the phase adds to the scenario's static GTFS, so
	// switching to the phase changes the bundle and the hash metadata.json
	// reports for it; see Simulator.staticZip.
	StaticStops []Stop `yaml:"static_stops"`
}

// configured reports whether the consumer configuration lists the scenario
// while this phase is active.
func (p *Phase) configured() bool {
	return p.Configured == nil || *p.Configured
}

// staticKey identifies what the phase adds to the static GTFS. Two phases
// with the same key serve the same bundle.
func (p *Phase) staticKey() string {
	return fmt.Sprint(p.StaticStops)
}

// OBAState is what the fake OBA server reports in metrics.json.
type OBAState struct {
	UnmatchedStops []string `yaml:"unmatched_stops"`
	UnmatchedTrips []string `yaml:"unmatched_trips"`
	// AgencyListed false leaves the agency out of metrics.json, as OBA does
	// when it stops serving the agency: out of agencyIDs and out of every
	// per-agency count and list. Nil means listed.
	AgencyListed *bool `yaml:"agency_listed"`
}

// agencyListed reports whether metrics.json lists the scenario's agency.
func (o OBAState) agencyListed() bool {
	return o.AgencyListed == nil || *o.AgencyListed
}

// Faults break individual endpoints.
type Faults struct {
	VehiclePositions Fault `yaml:"vehicle_positions"`
	TripUpdates      Fault `yaml:"trip_updates"`
	OBA              Fault `yaml:"oba"`
	Static           Fault `yaml:"static"`
}

// Fault makes an endpoint answer with an HTTP status, a broken body, or a
// delay. A zero Fault serves the normal response.
type Fault struct {
	Status int      `yaml:"status"`
	Body   string   `yaml:"body"` // empty, truncated, garbage
	Delay  Duration `yaml:"delay"`
	// HeaderTimestampOffset shifts the GTFS-RT header timestamp.
	HeaderTimestampOffset Duration `yaml:"header_timestamp_offset"`
}

// Duration reads Go duration strings such as "90s" or "-10m" from YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

// LoadScenarios reads every *.yaml file in dir.
func LoadScenarios(dir string) (map[string]*Scenario, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	out := make(map[string]*Scenario)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var s Scenario
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		dec.KnownFields(true)
		if err := dec.Decode(&s); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if s.Name == "" {
			s.Name = strings.TrimSuffix(filepath.Base(f), ".yaml")
		}
		if err := s.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if _, dup := out[s.Name]; dup {
			return nil, fmt.Errorf("%s: duplicate scenario name %q", f, s.Name)
		}
		out[s.Name] = &s
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scenarios found in %s", dir)
	}
	return out, nil
}

func (s *Scenario) validate() error {
	if s.Agency.ID == "" || s.Agency.Name == "" {
		return fmt.Errorf("agency.id and agency.name are required")
	}
	if s.Agency.Timezone == "" {
		s.Agency.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(s.Agency.Timezone); err != nil {
		return fmt.Errorf("agency.timezone: %w", err)
	}
	stops := map[string]bool{}
	for _, st := range s.Stops {
		stops[st.ID] = true
	}
	routes := map[string]bool{}
	for _, r := range s.Routes {
		routes[r.ID] = true
	}
	trips := map[string]bool{}
	for _, t := range s.Trips {
		if !routes[t.Route] {
			return fmt.Errorf("trip %s: unknown route %q", t.ID, t.Route)
		}
		if len(t.Stops) < 2 {
			return fmt.Errorf("trip %s: needs at least two stops", t.ID)
		}
		for _, id := range t.Stops {
			if !stops[id] {
				return fmt.Errorf("trip %s: unknown stop %q", t.ID, id)
			}
		}
		trips[t.ID] = true
	}
	vehicles := map[string]bool{}
	for _, v := range s.Vehicles {
		if !trips[v.Trip] {
			return fmt.Errorf("vehicle %s: unknown trip %q", v.ID, v.Trip)
		}
		if v.Lat == nil || v.Lon == nil {
			return fmt.Errorf("vehicle %s: baseline lat and lon are required", v.ID)
		}
		vehicles[v.ID] = true
	}
	if len(s.Phases) == 0 {
		s.Phases = []Phase{{Name: "baseline"}}
	}
	if err := checkRequires("requires", s.Requires); err != nil {
		return err
	}
	names := map[string]bool{}
	for i := range s.Phases {
		p := &s.Phases[i]
		if p.Name == "" {
			return fmt.Errorf("every phase needs a name")
		}
		if names[p.Name] {
			return fmt.Errorf("duplicate phase %q", p.Name)
		}
		names[p.Name] = true
		for id := range p.Vehicles {
			if !vehicles[id] {
				return fmt.Errorf("phase %s: unknown vehicle %q", p.Name, id)
			}
		}
		if err := s.checkVehicleStops(p); err != nil {
			return err
		}
		added := map[string]bool{}
		for _, st := range p.StaticStops {
			switch {
			case st.ID == "":
				return fmt.Errorf("phase %s: static_stops: every stop needs an id", p.Name)
			case stops[st.ID] || added[st.ID]:
				return fmt.Errorf("phase %s: static_stops: stop %q is already in the static GTFS", p.Name, st.ID)
			}
			added[st.ID] = true
		}
		if p.Requires == nil {
			p.Requires = s.Requires
		}
		// Every phase must say what it needs. A phase exists to be checked, and
		// a check only means something once the consumer has read the data the
		// phase is about, healthy and recovered phases included. A default
		// would be a guess that nobody notices going stale.
		if len(p.Requires) == 0 {
			return fmt.Errorf("phase %s: requires is missing; list the resources a consumer must fetch in this phase, on the phase or the scenario", p.Name)
		}
		if err := checkRequires("phase "+p.Name+": requires", p.Requires); err != nil {
			return err
		}
		// A consumer stops fetching a scenario it no longer has in its
		// configuration, so the configuration is the only thing it can still
		// be waited for.
		if !p.configured() {
			for _, r := range p.Requires {
				if r != resConsumerConfig {
					return fmt.Errorf("phase %s: requires %q, but the phase sets configured: false, so a consumer stops fetching it; require only %s", p.Name, r, resConsumerConfig)
				}
			}
		}
	}
	return nil
}

// checkVehicleStops rejects a vehicle whose stop, in the phase, isn't on its
// trip. The feed would then describe a vehicle at a stop its trip never
// visits, which is invalid transit data of its own, and a test meant for
// another anomaly would also be testing that.
func (s *Scenario) checkVehicleStops(p *Phase) error {
	for _, v := range s.Vehicles {
		st := v.VehicleState.merge(p.Vehicles[v.ID])
		if st.Stop == nil {
			continue
		}
		if s.trip(v.Trip).stopSequence(*st.Stop) == 0 {
			return fmt.Errorf("phase %s: vehicle %s: stop %q isn't on trip %s", p.Name, v.ID, *st.Stop, v.Trip)
		}
	}
	return nil
}

// checkRequires rejects unknown resources and those that can't be required,
// at startup, so a mistake in a scenario file fails loudly instead of making
// a test wait until it times out.
func checkRequires(field string, list []string) error {
	seen := map[string]bool{}
	for _, r := range list {
		switch {
		case !knownResources[r]:
			return fmt.Errorf("%s: unknown resource %q", field, r)
		case !requirable[r]:
			return fmt.Errorf("%s: %q can't be required: consumers don't fetch it on every collection, so a test would wait for it forever", field, r)
		case seen[r]:
			return fmt.Errorf("%s: %q is listed twice", field, r)
		}
		seen[r] = true
	}
	return nil
}

func (s *Scenario) phaseIndex(name string) int {
	for i, p := range s.Phases {
		if p.Name == name {
			return i
		}
	}
	return -1
}

// stopSequence returns the stop_sequence of stopID in the trip, numbered from
// 1 as in stop_times.txt, or 0 if the trip doesn't visit it.
func (t *Trip) stopSequence(stopID string) int {
	for i, id := range t.Stops {
		if id == stopID {
			return i + 1
		}
	}
	return 0
}

func (s *Scenario) trip(id string) *Trip {
	for i := range s.Trips {
		if s.Trips[i].ID == id {
			return &s.Trips[i]
		}
	}
	return nil
}

func sortedNames(m map[string]*Scenario) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
