package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/julienschmidt/httprouter"
	"watchdog.onebusaway.org/internal/db"
	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/db/dbtest"
)

const vehicleAnomalyTypesPath = "/v1/vehicle-anomaly-types"

// newVehicleAnomalyTypesRouter mounts E30 and E31 for GET and HEAD on a service using pool.
func newVehicleAnomalyTypesRouter(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	s, _ := newTestService(t)
	s.Pool = db.NewPoolRef(pool)
	router := httprouter.New()
	router.GET(vehicleAnomalyTypesPath, s.listVehicleAnomalyTypes)
	router.HEAD(vehicleAnomalyTypesPath, s.listVehicleAnomalyTypes)
	router.GET(vehicleAnomalyTypesPath+"/:anomaly_code", s.getVehicleAnomalyType)
	router.HEAD(vehicleAnomalyTypesPath+"/:anomaly_code", s.getVehicleAnomalyType)
	router.GET(vehicleAnomalyTypesPath+"/:anomaly_code/rule-versions", s.listVehicleAnomalyRuleVersions)
	router.HEAD(vehicleAnomalyTypesPath+"/:anomaly_code/rule-versions", s.listVehicleAnomalyRuleVersions)
	return router
}

func TestListVehicleAnomalyTypes_RejectsUnknownParameter(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, nil)
	wantInvalidParam(t, doGet(t, router, vehicleAnomalyTypesPath+"?foo=1", nil), "foo")
}

func TestListVehicleAnomalyTypes_Head(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	get := doGet(t, router, vehicleAnomalyTypesPath, nil)
	head := headRequest(t, router, vehicleAnomalyTypesPath)
	if get.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want %d", get.Code, http.StatusOK)
	}
	if head.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want %d", head.Code, http.StatusOK)
	}
	for _, rec := range []struct {
		name string
		code int
		h    http.Header
	}{{"GET", get.Code, get.Header()}, {"HEAD", head.Code, head.Header()}} {
		if got := rec.h.Get("Cache-Control"); got != "private, max-age=30" {
			t.Errorf("%s Cache-Control = %q, want %q", rec.name, got, "private, max-age=30")
		}
		for _, h := range []string{"ETag", "Content-Type"} {
			if rec.h.Get(h) == "" {
				t.Errorf("%s %s is empty", rec.name, h)
			}
		}
	}
	for _, h := range []string{"Cache-Control", "ETag", "Content-Type"} {
		if head.Header().Get(h) != get.Header().Get(h) {
			t.Errorf("HEAD %s = %q, GET %s = %q", h, head.Header().Get(h), h, get.Header().Get(h))
		}
	}
	// net/http drops a HEAD body itself, so the body is not compared here.
}

// TestListVehicleAnomalyTypes_Seeded checks the three types the migration seeds,
// in anomaly_code order, with their links.
func TestListVehicleAnomalyTypes_Seeded(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	body := decodeEpisodeBody(t, doGet(t, router, vehicleAnomalyTypesPath, nil))

	item := func(code, description string) map[string]any {
		return map[string]any{
			"anomaly_code": code,
			"description":  description,
			"links": map[string]any{
				"self":          vehicleAnomalyTypesPath + "/" + code,
				"rule_versions": vehicleAnomalyTypesPath + "/" + code + "/rule-versions",
			},
		}
	}
	want := map[string]any{
		"items": []any{
			item("invalid_coordinate", "The vehicle position has coordinates that fail validation."),
			item("invalid_timestamp", "The vehicle's GTFS-Realtime source timestamp fails validation (future clock skew, millisecond encoding, or non-positive)."),
			item("stale_source_timestamp", "The vehicle's GTFS-Realtime source timestamp is older than the stale threshold."),
			item("stopped_out_of_bounds", "The vehicle is STOPPED_AT a location outside the applicable bounding box."),
		},
		"links": map[string]any{"self": vehicleAnomalyTypesPath},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("body =\n%v\nwant\n%v", body, want)
	}
}

const staleSourceTypePath = vehicleAnomalyTypesPath + "/stale_source_timestamp"

// TestGetVehicleAnomalyType_Seeded checks one seeded type by its code (E31).
func TestGetVehicleAnomalyType_Seeded(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	body := decodeEpisodeBody(t, doGet(t, router, staleSourceTypePath, nil))
	want := map[string]any{
		"anomaly_code": "stale_source_timestamp",
		"description":  "The vehicle's GTFS-Realtime source timestamp is older than the stale threshold.",
		"links": map[string]any{
			"self":          staleSourceTypePath,
			"rule_versions": staleSourceTypePath + "/rule-versions",
		},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("body =\n%v\nwant\n%v", body, want)
	}
}

const invalidTimestampTypePath = vehicleAnomalyTypesPath + "/invalid_timestamp"

// TestGetVehicleAnomalyType_InvalidTimestamp checks the seeded invalid_timestamp type by its code.
func TestGetVehicleAnomalyType_InvalidTimestamp(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	body := decodeEpisodeBody(t, doGet(t, router, invalidTimestampTypePath, nil))
	want := map[string]any{
		"anomaly_code": "invalid_timestamp",
		"description":  "The vehicle's GTFS-Realtime source timestamp fails validation (future clock skew, millisecond encoding, or non-positive).",
		"links": map[string]any{
			"self":          invalidTimestampTypePath,
			"rule_versions": invalidTimestampTypePath + "/rule-versions",
		},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("body =\n%v\nwant\n%v", body, want)
	}
}

// TestGetVehicleAnomalyType_ReturnsRepresentation inserts its own type and
// checks every field and link of the response.
func TestGetVehicleAnomalyType_ReturnsRepresentation(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	if err := dbtest.Exec(pool, `INSERT INTO vehicle_anomaly_type (anomaly_code, description) VALUES ('test_type', 'A test type.')`); err != nil {
		t.Fatal(err)
	}
	router := newVehicleAnomalyTypesRouter(t, pool)
	rec := doGet(t, router, vehicleAnomalyTypesPath+"/test_type", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	var got struct {
		AnomalyCode string            `json:"anomaly_code"`
		Description string            `json:"description"`
		Links       map[string]string `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.AnomalyCode != "test_type" || got.Description != "A test type." {
		t.Errorf("anomaly_code, description = %q, %q", got.AnomalyCode, got.Description)
	}
	wantLinks := map[string]string{
		"self":          vehicleAnomalyTypesPath + "/test_type",
		"rule_versions": vehicleAnomalyTypesPath + "/test_type/rule-versions",
	}
	if !reflect.DeepEqual(got.Links, wantLinks) {
		t.Errorf("links = %v, want %v", got.Links, wantLinks)
	}
}

func TestGetVehicleAnomalyType_UnknownCodeIsNotFound(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	rec := doGet(t, router, vehicleAnomalyTypesPath+"/no_such_type", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var problem struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatalf("decode problem: %v; body %s", err, rec.Body)
	}
	if problem.Title != "Not found" {
		t.Errorf("title = %q, want %q", problem.Title, "Not found")
	}
}

// TestGetVehicleAnomalyType_MalformedIDReturns404 checks codes that cannot name
// a type. They are not numeric IDs, so they match no row.
func TestGetVehicleAnomalyType_MalformedIDReturns404(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	for _, code := range []string{"abc", "0", "-1"} {
		rec := doGet(t, router, vehicleAnomalyTypesPath+"/"+code, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("code %q: status = %d, want %d", code, rec.Code, http.StatusNotFound)
		}
	}
}

func TestGetVehicleAnomalyType_RejectsUnknownParameter(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, nil)
	wantInvalidParam(t, doGet(t, router, staleSourceTypePath+"?foo=1", nil), "foo")
}

func TestGetVehicleAnomalyType_ETag(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	first := doGet(t, router, staleSourceTypePath, nil)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("response has no ETag")
	}
	again := doGet(t, router, staleSourceTypePath, map[string]string{"If-None-Match": etag})
	if again.Code != http.StatusNotModified {
		t.Errorf("status with If-None-Match = %d, want %d", again.Code, http.StatusNotModified)
	}
	if again.Body.Len() != 0 {
		t.Errorf("304 body = %q, want empty", again.Body.String())
	}
}

// TestGetVehicleAnomalyType_Head checks HEAD over a real connection: net/http
// sends the status and headers of GET and no body.
func TestGetVehicleAnomalyType_Head(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))
	srv := httptest.NewServer(router)
	defer srv.Close()

	get, err := http.Get(srv.URL + staleSourceTypePath)
	if err != nil {
		t.Fatal(err)
	}
	get.Body.Close()
	head, err := http.Head(srv.URL + staleSourceTypePath)
	if err != nil {
		t.Fatal(err)
	}
	defer head.Body.Close()
	if get.StatusCode != http.StatusOK || head.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, HEAD status = %d, want both %d", get.StatusCode, head.StatusCode, http.StatusOK)
	}
	for _, h := range []string{"Cache-Control", "ETag", "Content-Type"} {
		if head.Header.Get(h) != get.Header.Get(h) {
			t.Errorf("HEAD %s = %q, GET %s = %q", h, head.Header.Get(h), h, get.Header.Get(h))
		}
	}
	body, err := io.ReadAll(head.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 0 {
		t.Errorf("HEAD body has %d bytes, want 0", len(body))
	}
}

// TestAnomalyTypeLoader loads three types by anomaly_type_id in one call. Each
// value must equal the endpoint's representation for that code.
func TestAnomalyTypeLoader(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	codes := []string{"invalid_coordinate", "stale_source_timestamp", "stopped_out_of_bounds"}
	var ids []int64
	for _, code := range codes {
		ids = append(ids, dbtest.ID(t, pool, `SELECT anomaly_type_id::bigint FROM vehicle_anomaly_type WHERE anomaly_code = $1`, code))
	}
	q := dbgen.New(pool)
	reps, err := loadVehicleAnomalyTypes(context.Background(), q, ids)
	if err != nil {
		t.Fatalf("loader: %v", err)
	}
	if len(reps) != len(codes) {
		t.Fatalf("loader returned %d values, want %d", len(reps), len(codes))
	}
	router := newVehicleAnomalyTypesRouter(t, pool)
	for i, code := range codes {
		rec := doGet(t, router, vehicleAnomalyTypesPath+"/"+code, nil)
		var endpoint map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &endpoint); err != nil {
			t.Fatalf("decode %s: %v", code, err)
		}
		// The loader's value is the same struct the endpoint encodes.
		raw, err := json.Marshal(reps[ids[i]])
		if err != nil {
			t.Fatal(err)
		}
		var fromLoader map[string]any
		if err := json.Unmarshal(raw, &fromLoader); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(fromLoader, endpoint) {
			t.Errorf("%s: loader = %v, endpoint = %v", code, fromLoader, endpoint)
		}
	}
}

// insertRuleVersion inserts a rule version for the seeded anomaly type code and
// returns its rule_version_id.
func insertRuleVersion(t *testing.T, pool *pgxpool.Pool, code string, logic int32, name string,
	build *string, effectiveAt time.Time, stale *int32, speed *float64) int64 {
	t.Helper()
	return dbtest.ID(t, pool, `INSERT INTO vehicle_anomaly_rule_version
		(anomaly_type_id, rule_logic_version, version_name, watchdog_build_version,
		 effective_at, stale_age_threshold_seconds, reported_speed_threshold_mps)
		SELECT anomaly_type_id, $2, $3, $4, $5, $6, $7 FROM vehicle_anomaly_type WHERE anomaly_code = $1
		RETURNING rule_version_id`, code, logic, name, build, effectiveAt, stale, speed)
}

func TestRuleVersionLoader(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	build := "v1.2.3"
	stale := int32(150)
	speed := 45.5
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ids := []int64{
		insertRuleVersion(t, pool, "stale_source_timestamp", 1, "stale > 150s", &build, base, &stale, nil),
		insertRuleVersion(t, pool, "invalid_coordinate", 1, "logic 1", nil, base.Add(time.Hour), nil, nil),
		insertRuleVersion(t, pool, "stopped_out_of_bounds", 2, "speed cap", nil, base.Add(2*time.Hour), nil, &speed),
	}

	q := dbgen.New(pool)
	loaded, err := loadVehicleAnomalyRuleVersions(context.Background(), q, ids)
	if err != nil {
		t.Fatalf("loader: %v", err)
	}
	if len(loaded) != len(ids) {
		t.Fatalf("loader returned %d values, want %d", len(loaded), len(ids))
	}
	router := newVehicleAnomalyRuleVersionsRouter(t, pool)
	for _, id := range ids {
		want := decodeEpisodeBody(t, doGet(t, router, ruleVersionPath(id), nil))
		raw, err := json.Marshal(loaded[id])
		if err != nil {
			t.Fatalf("marshal loader value: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("decode loader value: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("rule version %d: loader value =\n%v\nwant endpoint body\n%v", id, got, want)
		}
	}
}

// newVehicleAnomalyRuleVersionsRouter mounts E33 for GET and HEAD on a service
// using pool. The service has every include loader registered.
func newVehicleAnomalyRuleVersionsRouter(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	s, _ := newTestService(t)
	s.Pool = db.NewPoolRef(pool)
	router := httprouter.New()
	router.GET(vehicleAnomalyRuleVersionsPath+":rule_version_id", s.getVehicleAnomalyRuleVersion)
	router.HEAD(vehicleAnomalyRuleVersionsPath+":rule_version_id", s.getVehicleAnomalyRuleVersion)
	return router
}

// ruleVersionPath is the E33 path of one rule version.
func ruleVersionPath(id int64) string {
	return fmt.Sprintf("%s%d", vehicleAnomalyRuleVersionsPath, id)
}

func TestGetVehicleAnomalyRuleVersion_ReturnsRepresentation(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	build := "v1.2.3"
	stale := int32(150)
	speed := 0.5
	// A non-UTC offset checks the output is converted to UTC.
	effective := time.Date(2026, 10, 1, 5, 0, 0, 123456000, time.FixedZone("PDT", -7*3600))
	full := insertRuleVersion(t, pool, "stale_source_timestamp", 3, "stale > 150s", &build, effective, &stale, &speed)
	empty := insertRuleVersion(t, pool, "invalid_coordinate", 1, "logic 1", nil, effective, nil, nil)
	router := newVehicleAnomalyRuleVersionsRouter(t, pool)

	got := decodeEpisodeBody(t, doGet(t, router, ruleVersionPath(full), nil))
	want := map[string]any{
		"rule_version_id":              float64(full),
		"anomaly_type":                 "stale_source_timestamp",
		"rule_logic_version":           float64(3),
		"version_name":                 "stale > 150s",
		"watchdog_build_version":       "v1.2.3",
		"effective_at":                 "2026-10-01T12:00:00.123456Z",
		"stale_age_threshold_seconds":  float64(150),
		"reported_speed_threshold_mps": 0.5,
		"links": map[string]any{
			"self":         ruleVersionPath(full),
			"anomaly_type": "/v1/vehicle-anomaly-types/stale_source_timestamp",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("body =\n%v\nwant\n%v", got, want)
	}

	// Nullable fields are present as null.
	got = decodeEpisodeBody(t, doGet(t, router, ruleVersionPath(empty), nil))
	for _, name := range []string{"watchdog_build_version", "stale_age_threshold_seconds", "reported_speed_threshold_mps"} {
		v, ok := got[name]
		if !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", name, v, ok)
		}
	}
	if len(got) != len(want) {
		t.Errorf("body has %d fields, want %d: %v", len(got), len(want), got)
	}

	// include=anomaly_type adds the E31 body under its link URL.
	typeURL := "/v1/vehicle-anomaly-types/stale_source_timestamp"
	got = decodeEpisodeBody(t, doGet(t, router, ruleVersionPath(full)+"?include=anomaly_type", nil))
	inc, ok := got["included"].(map[string]any)
	if !ok || len(inc) != 1 {
		t.Fatalf("included = %v, want one entry", got["included"])
	}
	wantType := decodeEpisodeBody(t, doGet(t, newVehicleAnomalyTypesRouter(t, pool), typeURL, nil))
	if !reflect.DeepEqual(inc[typeURL], wantType) {
		t.Errorf("included[%s] = %v, want %v", typeURL, inc[typeURL], wantType)
	}
}

func TestGetVehicleAnomalyRuleVersion_UnknownIDReturns404(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	wantNotFound(t, doGet(t, newVehicleAnomalyRuleVersionsRouter(t, pool), ruleVersionPath(999999), nil))
}

func TestGetVehicleAnomalyRuleVersion_MalformedIDReturns404(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	router := newVehicleAnomalyRuleVersionsRouter(t, pool)
	for _, id := range []string{"abc", "0", "-1"} {
		t.Run(id, func(t *testing.T) {
			wantNotFound(t, doGet(t, router, vehicleAnomalyRuleVersionsPath+id, nil))
		})
	}
}

func TestGetVehicleAnomalyRuleVersion_RejectsUnknownParameter(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	id := insertRuleVersion(t, pool, "invalid_coordinate", 1, "logic 1", nil, time.Now(), nil, nil)
	wantInvalidParam(t, doGet(t, newVehicleAnomalyRuleVersionsRouter(t, pool), ruleVersionPath(id)+"?foo=1", nil), "foo")
}

func TestGetVehicleAnomalyRuleVersion_ETag(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	id := insertRuleVersion(t, pool, "invalid_coordinate", 1, "logic 1", nil, time.Now(), nil, nil)
	router := newVehicleAnomalyRuleVersionsRouter(t, pool)

	first := doGet(t, router, ruleVersionPath(id), nil)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	if got := first.Header().Get("Cache-Control"); got != "private, max-age=86400" {
		t.Errorf("Cache-Control = %q, want private, max-age=86400", got)
	}
	if got := first.Header().Get("Last-Modified"); got != "" {
		t.Errorf("Last-Modified = %q, want none", got)
	}
	second := doGet(t, router, ruleVersionPath(id), map[string]string{"If-None-Match": etag})
	if second.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", second.Code)
	}
	if second.Body.Len() != 0 {
		t.Errorf("304 body = %q, want empty", second.Body)
	}
}

func TestGetVehicleAnomalyRuleVersion_CachePolicy(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	id := insertRuleVersion(t, pool, "invalid_coordinate", 1, "logic 1", nil, time.Now(), nil, nil)
	router := newVehicleAnomalyRuleVersionsRouter(t, pool)

	for _, tc := range []struct {
		name, query, wantCache string
	}{
		{name: "without include", wantCache: "private, max-age=86400"},
		{name: "with anomaly_type include", query: "?include=anomaly_type", wantCache: "private, max-age=30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doGet(t, router, ruleVersionPath(id)+tc.query, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Errorf("Cache-Control = %q, want %q", got, tc.wantCache)
			}
			if got := rec.Header().Get("Last-Modified"); got != "" {
				t.Errorf("Last-Modified = %q, want none", got)
			}
		})
	}
}

func TestGetVehicleAnomalyRuleVersion_Head(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	id := insertRuleVersion(t, pool, "invalid_coordinate", 1, "logic 1", nil, time.Now(), nil, nil)
	router := newVehicleAnomalyRuleVersionsRouter(t, pool)

	get := doGet(t, router, ruleVersionPath(id), nil)
	head := headRequest(t, router, ruleVersionPath(id))
	if head.Code != get.Code {
		t.Errorf("HEAD status = %d, GET status = %d", head.Code, get.Code)
	}
	for _, h := range []string{"Cache-Control", "ETag", "Content-Type"} {
		if head.Header().Get(h) != get.Header().Get(h) {
			t.Errorf("HEAD %s = %q, GET %s = %q", h, head.Header().Get(h), h, get.Header().Get(h))
		}
	}
	// net/http drops a HEAD body itself, so only the headers are compared here.
}

// ruleVersionsPath is the E32 path of one anomaly type's rule history.
func ruleVersionsPath(code string) string {
	return vehicleAnomalyTypesPath + "/" + code + "/rule-versions"
}

func TestListVehicleAnomalyRuleVersions_RejectsUnknownParameter(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))

	wantInvalidParam(t, doGet(t, router, ruleVersionsPath(episodeTypeStaleSource)+"?foo=1", nil), "foo")
}

// TestListVehicleAnomalyRuleVersions_Head uses a real server: httptest's
// recorder keeps a HEAD body, but net/http drops it on the wire.
func TestListVehicleAnomalyRuleVersions_Head(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	insertRuleVersion(t, pool, episodeTypeStaleSource, 1, "v1", nil, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), nil, nil)
	srv := httptest.NewServer(newVehicleAnomalyTypesRouter(t, pool))
	defer srv.Close()
	path := ruleVersionsPath(episodeTypeStaleSource)

	get, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	get.Body.Close()
	head, err := http.Head(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer head.Body.Close()
	if get.StatusCode != http.StatusOK || head.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, HEAD status = %d, want both %d", get.StatusCode, head.StatusCode, http.StatusOK)
	}
	for _, h := range []string{"Content-Type", "Cache-Control", "ETag"} {
		if head.Header.Get(h) != get.Header.Get(h) {
			t.Errorf("HEAD %s = %q, GET %s = %q", h, head.Header.Get(h), h, get.Header.Get(h))
		}
	}
	body, err := io.ReadAll(head.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 0 {
		t.Errorf("HEAD body has %d bytes, want 0", len(body))
	}
}

// TestListVehicleAnomalyRuleVersions_Order inserts three versions of one type out
// of order, plus a version of another type, and expects newest effective_at first.
func TestListVehicleAnomalyRuleVersions_Order(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	mid := insertRuleVersion(t, pool, episodeTypeStaleSource, 2, "mid", nil, base.Add(24*time.Hour), nil, nil)
	oldest := insertRuleVersion(t, pool, episodeTypeStaleSource, 1, "oldest", nil, base, nil, nil)
	newest := insertRuleVersion(t, pool, episodeTypeStaleSource, 3, "newest", nil, base.Add(48*time.Hour), nil, nil)
	insertRuleVersion(t, pool, episodeTypeInvalidCoordinate, 1, "other", nil, base.Add(72*time.Hour), nil, nil)
	router := newVehicleAnomalyTypesRouter(t, pool)

	rec := doGet(t, router, ruleVersionsPath(episodeTypeStaleSource), nil)
	wantStatus(t, rec, http.StatusOK)
	items := decodeEpisodeBody(t, rec)["items"].([]any)
	var got []int64
	for _, item := range items {
		got = append(got, int64(item.(map[string]any)["rule_version_id"].(float64)))
	}
	if want := []int64{newest, mid, oldest}; !reflect.DeepEqual(got, want) {
		t.Errorf("rule versions = %v, want %v", got, want)
	}
}

// TestListVehicleAnomalyRuleVersions_ReturnsRepresentation compares the whole
// body for one version with every field set.
func TestListVehicleAnomalyRuleVersions_ReturnsRepresentation(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	build := "watchdog-1.4.0"
	stale := int32(300)
	speed := 12.5
	id := insertRuleVersion(t, pool, episodeTypeStaleSource, 3, "tight", &build,
		time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), &stale, &speed)
	router := newVehicleAnomalyTypesRouter(t, pool)

	rec := doGet(t, router, ruleVersionsPath(episodeTypeStaleSource), nil)
	wantStatus(t, rec, http.StatusOK)
	want := fmt.Sprintf(`{
	  "items": [{
	    "rule_version_id": %[1]d,
	    "anomaly_type": "stale_source_timestamp",
	    "rule_logic_version": 3,
	    "version_name": "tight",
	    "watchdog_build_version": "watchdog-1.4.0",
	    "effective_at": "2026-11-01T10:00:00Z",
	    "stale_age_threshold_seconds": 300,
	    "reported_speed_threshold_mps": 12.5,
	    "links": {
	      "self": "/v1/vehicle-anomaly-rule-versions/%[1]d",
	      "anomaly_type": "/v1/vehicle-anomaly-types/stale_source_timestamp"
	    }
	  }],
	  "links": {
	    "self": "/v1/vehicle-anomaly-types/stale_source_timestamp/rule-versions",
	    "anomaly_type": "/v1/vehicle-anomaly-types/stale_source_timestamp"
	  }
	}`, id)
	assertJSONEqual(t, want, rec.Body.Bytes())
}

func TestListVehicleAnomalyRuleVersions_EmptyItemsIsArray(t *testing.T) {
	// The migration seeds no rule versions, so a seeded type has an empty history.
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))

	rec := doGet(t, router, ruleVersionsPath(episodeTypeInvalidCoordinate), nil)
	wantStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Errorf("body = %s, want items encoded as []", rec.Body)
	}
}

func TestListVehicleAnomalyRuleVersions_UnknownType(t *testing.T) {
	router := newVehicleAnomalyTypesRouter(t, dbtest.NewMigratedPool(t))

	wantNotFound(t, doGet(t, router, ruleVersionsPath("no_such_type"), nil))
}

// TestListVehicleAnomalyRuleVersions_IncludeAnomalyType adds one entry for the
// type, however many versions it has.
func TestListVehicleAnomalyRuleVersions_IncludeAnomalyType(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	insertRuleVersion(t, pool, episodeTypeStaleSource, 1, "v1", nil, base, nil, nil)
	insertRuleVersion(t, pool, episodeTypeStaleSource, 2, "v2", nil, base.Add(time.Hour), nil, nil)
	router := newVehicleAnomalyTypesRouter(t, pool)

	body := decodeEpisodeBody(t, doGet(t, router, ruleVersionsPath(episodeTypeStaleSource)+"?include=anomaly_type", nil))
	wantURL := "/v1/vehicle-anomaly-types/" + episodeTypeStaleSource
	got, ok := body["included"].(map[string]any)
	if !ok || len(got) != 1 {
		t.Fatalf("included = %v, want one entry", body["included"])
	}
	entry, ok := got[wantURL].(map[string]any)
	if !ok {
		t.Fatalf("included has no entry for %s: %v", wantURL, got)
	}
	if entry["anomaly_code"] != episodeTypeStaleSource {
		t.Errorf("included anomaly_code = %v, want %s", entry["anomaly_code"], episodeTypeStaleSource)
	}
}

func TestListVehicleAnomalyRuleVersions_CachePolicy(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	insertRuleVersion(t, pool, episodeTypeStaleSource, 1, "v1", nil, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), nil, nil)
	router := newVehicleAnomalyTypesRouter(t, pool)

	for _, path := range []string{
		ruleVersionsPath(episodeTypeStaleSource),
		ruleVersionsPath(episodeTypeStaleSource) + "?include=anomaly_type",
	} {
		rec := doGet(t, router, path, nil)
		wantStatus(t, rec, http.StatusOK)
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=30" {
			t.Errorf("%s: Cache-Control = %q, want %q", path, got, "private, max-age=30")
		}
		if rec.Header().Get("ETag") == "" {
			t.Errorf("%s: no ETag", path)
		}
		if rec.Header().Get("Last-Modified") != "" {
			t.Errorf("%s: Last-Modified is set, want none", path)
		}
	}
}
