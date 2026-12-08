package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// staticState reads the static-change scenario's bundle and metadata hash.
func staticState(t *testing.T, base string) (zipBytes []byte, hash string) {
	t.Helper()
	status, zipBytes := get(t, base+"/s/static-change/gtfs.zip")
	if status != 200 {
		t.Fatalf("gtfs.zip: status %d", status)
	}
	status, body := get(t, base+"/s/static-change/api/v2/metadata.json")
	if status != 200 {
		t.Fatalf("metadata.json: status %d: %s", status, body)
	}
	var m struct {
		StaticGtfsHash string `json:"staticGtfsHash"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return zipBytes, m.StaticGtfsHash
}

func zipFile(t *testing.T, b []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := zr.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	content, _ := io.ReadAll(f)
	return string(content)
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestMetadataHashFollowsTheBundle checks that metadata.json reports the hash
// of the zip the phase serves, that static_stops change both, and that going
// back to the scenario's own stops gives a hash not seen before.
func TestMetadataHashFollowsTheBundle(t *testing.T) {
	_, srv := newTestSim(t)
	healthy, healthyHash := staticState(t, srv.URL)
	if healthyHash != sha(healthy) {
		t.Fatalf("healthy: metadata hash %s, zip hash %s", healthyHash, sha(healthy))
	}
	if strings.Contains(zipFile(t, healthy, "stops.txt"), "GHOST") {
		t.Fatal("healthy: GHOST is in stops.txt")
	}

	setPhase(t, srv, "static-change", "reporting")
	if _, h := staticState(t, srv.URL); h != healthyHash {
		t.Errorf("reporting: hash changed to %s without a static change", h)
	}

	// ghost-unavailable reports a new hash but fails every download, and its
	// bundle differs from ghost-added's, so a consumer that holds off
	// retrying the failed hash still sees ghost-added's as new.
	setPhase(t, srv, "static-change", "ghost-unavailable")
	if status, _ := get(t, srv.URL+"/s/static-change/gtfs.zip"); status != 500 {
		t.Fatalf("ghost-unavailable: gtfs.zip status %d, want 500", status)
	}
	status, body := get(t, srv.URL+"/s/static-change/api/v2/metadata.json")
	if status != 200 {
		t.Fatalf("ghost-unavailable: metadata.json: status %d: %s", status, body)
	}
	var m struct {
		StaticGtfsHash string `json:"staticGtfsHash"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	unavailableHash := m.StaticGtfsHash
	if unavailableHash == "" || unavailableHash == healthyHash {
		t.Fatalf("ghost-unavailable: hash %q should be new: healthy %s", unavailableHash, healthyHash)
	}

	setPhase(t, srv, "static-change", "ghost-added")
	added, addedHash := staticState(t, srv.URL)
	if addedHash != sha(added) || addedHash == healthyHash || addedHash == unavailableHash {
		t.Fatalf("ghost-added: metadata hash %s, zip hash %s, healthy hash %s, ghost-unavailable hash %s", addedHash, sha(added), healthyHash, unavailableHash)
	}
	if !strings.Contains(zipFile(t, added, "stops.txt"), "GHOST,Ghost Stop") {
		t.Fatal("ghost-added: GHOST isn't in stops.txt")
	}

	setPhase(t, srv, "static-change", "cleared")
	cleared, clearedHash := staticState(t, srv.URL)
	if clearedHash != sha(cleared) || clearedHash == healthyHash || clearedHash == addedHash {
		t.Fatalf("cleared: hash %s should be new: healthy %s, ghost-added %s", clearedHash, healthyHash, addedHash)
	}
	if strings.Contains(zipFile(t, cleared, "stops.txt"), "GHOST") {
		t.Fatal("cleared: GHOST is still in stops.txt")
	}

	// Resetting to healthy serves the same stops as cleared, so the bundle
	// stays as it is and a consumer has nothing to download.
	control(t, srv, "static-change/reset", "")
	if _, h := staticState(t, srv.URL); h != clearedHash {
		t.Errorf("reset: hash %s, want cleared's %s", h, clearedHash)
	}
}

// TestUnchangedBundleKeepsItsBytes checks that a scenario without
// static_stops serves the same bundle in every phase.
func TestUnchangedBundleKeepsItsBytes(t *testing.T) {
	_, srv := newTestSim(t)
	_, before := get(t, srv.URL+"/s/vehicle-anomalies/gtfs.zip")
	setPhase(t, srv, "vehicle-anomalies", "faulty")
	_, after := get(t, srv.URL+"/s/vehicle-anomalies/gtfs.zip")
	if sha(before) != sha(after) {
		t.Error("the bundle changed with a phase that has no static_stops")
	}
	if v := zipFile(t, after, "feed_info.txt"); strings.Count(v, "-") != 2 {
		t.Errorf("feed_version has a generation: %s", v)
	}
}

func TestStaticStopsValidation(t *testing.T) {
	const base = `
agency: {id: a, name: A}
stops:
  - {id: S1, name: One, lat: 1, lon: 1}
  - {id: S2, name: Two, lat: 2, lon: 2}
routes:
  - {id: R1, short_name: "1", type: 3}
trips:
  - {id: T1, route: R1, stops: [S1, S2]}
requires: [vehicle_positions]
phases:
  - name: p
    static_stops:
`
	for name, c := range map[string]struct{ stops, want string }{
		"existing": {"      - {id: S1, name: Again, lat: 1, lon: 1}\n", `stop "S1" is already in the static GTFS`},
		"twice":    {"      - {id: X, name: X, lat: 1, lon: 1}\n      - {id: X, name: X, lat: 1, lon: 1}\n", `stop "X" is already in the static GTFS`},
		"no id":    {"      - {name: X, lat: 1, lon: 1}\n", "every stop needs an id"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(base+c.stops), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadScenarios(dir); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want one containing %q", err, c.want)
			}
		})
	}
}
