package geo

import (
	"archive/zip"
	"bytes"
	"math"
	"testing"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
)

const (
	testLat = 38.8895 // ~Union Station, Washington DC
	testLon = -77.0352
)

func floatPtr(v float64) *float64 { return &v }

func TestGetClusterID_StationChild(t *testing.T) {
	station := remoteGtfs.Stop{Id: "station-1", Type: remoteGtfs.StopType_Station}
	platform := remoteGtfs.Stop{
		Id:        "platform-1",
		Type:      remoteGtfs.StopType_Stop,
		Parent:    &station,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(platform)
	if !ok {
		t.Fatal("expected valid cluster for platform with station parent")
	}
	if cluster.StationID != "station-1" {
		t.Fatalf("expected station id station-1, got %q", cluster.StationID)
	}
	if cluster.ID[:3] != "s2_" {
		t.Fatalf("expected s2_ cluster id prefix, got %q", cluster.ID)
	}
}

func TestGetClusterID_StationMembershipDoesNotChangeGeometry(t *testing.T) {
	station := remoteGtfs.Stop{Id: "station-1", Type: remoteGtfs.StopType_Station}
	withStation := remoteGtfs.Stop{
		Id:        "platform-1",
		Type:      remoteGtfs.StopType_Stop,
		Parent:    &station,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	standalone := remoteGtfs.Stop{
		Id:        "platform-1",
		Type:      remoteGtfs.StopType_Stop,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	inStation, okA := getClusterID(withStation)
	alone, okB := getClusterID(standalone)
	if !okA || !okB {
		t.Fatal("both stops should produce valid clusters")
	}
	if inStation.ID != alone.ID {
		t.Errorf("cluster id depends on station membership: %q vs %q", inStation.ID, alone.ID)
	}
	if inStation.Latitude != alone.Latitude || inStation.Longitude != alone.Longitude {
		t.Errorf("cluster center depends on station membership: %+v vs %+v", inStation, alone)
	}
	if inStation.StationID == alone.StationID {
		t.Errorf("expected different station ids, got %q for both", inStation.StationID)
	}
}

func TestGetClusterID_StandaloneStop(t *testing.T) {
	stop := remoteGtfs.Stop{
		Id:        "platform-2",
		Type:      remoteGtfs.StopType_Stop,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(stop)
	if !ok {
		t.Fatal("expected valid cluster for standalone stop")
	}
	if cluster.StationID != NoStationID {
		t.Fatalf("expected station id %q, got %q", NoStationID, cluster.StationID)
	}
}

func TestGetClusterID_Station(t *testing.T) {
	station := remoteGtfs.Stop{
		Id:        "station-2",
		Type:      remoteGtfs.StopType_Station,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(station)
	if !ok {
		t.Fatal("expected valid cluster for a station")
	}
	if cluster.StationID != "station-2" {
		t.Fatalf("expected station id station-2, got %q", cluster.StationID)
	}
}

func TestGetClusterID_EntranceExit(t *testing.T) {
	station := remoteGtfs.Stop{Id: "station-3", Type: remoteGtfs.StopType_Station}
	entrance := remoteGtfs.Stop{
		Id:        "entrance-1",
		Type:      remoteGtfs.StopType_EntranceOrExit,
		Parent:    &station,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(entrance)
	if !ok {
		t.Fatal("expected valid cluster for entrance")
	}
	if cluster.StationID != "station-3" {
		t.Fatalf("expected station id station-3, got %q", cluster.StationID)
	}
}

func TestGetClusterID_BoardingAreaWithGrandparent(t *testing.T) {
	station := remoteGtfs.Stop{Id: "station-4", Type: remoteGtfs.StopType_Station}
	platform := remoteGtfs.Stop{
		Id:        "platform-4",
		Type:      remoteGtfs.StopType_Stop,
		Parent:    &station,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	boarding := remoteGtfs.Stop{
		Id:        "boarding-1",
		Type:      remoteGtfs.StopType_BoardingArea,
		Parent:    &platform,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(boarding)
	if !ok {
		t.Fatal("expected valid cluster for boarding area with grandparent station")
	}
	if cluster.StationID != "station-4" {
		t.Fatalf("expected station id station-4, got %q", cluster.StationID)
	}
}

func TestGetClusterID_BoardingAreaWithoutGrandparent(t *testing.T) {
	platform := remoteGtfs.Stop{
		Id:        "platform-5",
		Type:      remoteGtfs.StopType_Stop,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	boarding := remoteGtfs.Stop{
		Id:        "boarding-2",
		Type:      remoteGtfs.StopType_BoardingArea,
		Parent:    &platform,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(boarding)
	if !ok {
		t.Fatal("expected valid cluster for boarding area without grandparent")
	}
	if cluster.StationID != NoStationID {
		t.Fatalf("expected station id %q, got %q", NoStationID, cluster.StationID)
	}
}

func TestGetClusterID_TwoStationsInSameCell(t *testing.T) {
	stationA := remoteGtfs.Stop{Id: "station-a", Type: remoteGtfs.StopType_Station}
	stationB := remoteGtfs.Stop{Id: "station-b", Type: remoteGtfs.StopType_Station}

	// Two platforms with identical coordinates sit in the same S2 cell but
	// belong to different stations: they must not be merged into one series.
	platformA := remoteGtfs.Stop{
		Id:        "platform-a",
		Type:      remoteGtfs.StopType_Stop,
		Parent:    &stationA,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	platformB := remoteGtfs.Stop{
		Id:        "platform-b",
		Type:      remoteGtfs.StopType_Stop,
		Parent:    &stationB,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	clusterA, okA := getClusterID(platformA)
	clusterB, okB := getClusterID(platformB)
	if !okA || !okB {
		t.Fatal("expected both platforms to produce valid clusters")
	}
	if clusterA.ID != clusterB.ID {
		t.Fatalf("expected same cluster id, got %q vs %q", clusterA.ID, clusterB.ID)
	}
	if clusterA.StationID == clusterB.StationID {
		t.Fatalf("expected different station ids, got %q for both", clusterA.StationID)
	}
}

func TestGetClusterID_DeterministicAndNearStop(t *testing.T) {
	stop := remoteGtfs.Stop{
		Id:        "platform-6",
		Type:      remoteGtfs.StopType_Stop,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	first, okA := getClusterID(stop)
	second, okB := getClusterID(stop)
	if !okA || !okB {
		t.Fatal("expected valid cluster")
	}
	if first != second {
		t.Fatalf("expected deterministic cluster, got %+v then %+v", first, second)
	}
	if first.Latitude < -90 || first.Latitude > 90 || first.Longitude < -180 || first.Longitude > 180 {
		t.Fatalf("cluster center out of valid range: %+v", first)
	}
	// Level 13 cells span ~850-1225 m, so the center must be within ~1 km of the stop.
	if dist := haversineDistance(testLat, testLon, first.Latitude, first.Longitude); dist > 1200 {
		t.Fatalf("cluster center %.6f,%.6f is %.1f m away from stop", first.Latitude, first.Longitude, dist)
	}
}

func TestGetClusterID_MalformedHierarchy(t *testing.T) {
	platformParent := remoteGtfs.Stop{Id: "platform-x", Type: remoteGtfs.StopType_Stop}
	platform := remoteGtfs.Stop{
		Id:        "platform-7",
		Type:      remoteGtfs.StopType_Stop,
		Parent:    &platformParent,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	if _, ok := getClusterID(platform); ok {
		t.Fatal("expected malformed hierarchy (platform under platform) to be rejected")
	}
}

func TestGetClusterID_MissingCoordinates(t *testing.T) {
	stop := remoteGtfs.Stop{Id: "platform-8", Type: remoteGtfs.StopType_Stop}

	if _, ok := getClusterID(stop); ok {
		t.Fatal("expected stop without coordinates to be rejected")
	}
}

func TestGetClusterID_InvalidCoordinates(t *testing.T) {
	for _, tc := range []struct {
		name string
		lat  float64
		lon  float64
	}{
		{"null_island", 0, 0},
		{"inf_latitude", math.Inf(1), 0},
		{"out_of_bounds_lat", 91.0, 0},
		{"out_of_bounds_lon", 0, 181.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := remoteGtfs.Stop{
				Id:        "stop-invalid",
				Type:      remoteGtfs.StopType_Stop,
				Latitude:  floatPtr(tc.lat),
				Longitude: floatPtr(tc.lon),
			}
			if _, ok := getClusterID(stop); ok {
				t.Fatalf("expected stop with invalid coordinates (%v, %v) to be rejected", tc.lat, tc.lon)
			}
		})
	}
}

func TestGetClusterID_StopTypePlatformAndBoardingArea(t *testing.T) {
	station := remoteGtfs.Stop{Id: "station-platform", Type: remoteGtfs.StopType_Station}
	platform := remoteGtfs.Stop{
		Id:        "platform-child",
		Type:      remoteGtfs.StopType_Platform,
		Parent:    &station,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}

	cluster, ok := getClusterID(platform)
	if !ok {
		t.Fatal("expected valid cluster for StopType_Platform with station parent")
	}
	if cluster.StationID != station.Id {
		t.Fatalf("platform StationID = %q, want %q", cluster.StationID, station.Id)
	}

	danglingPlatform := remoteGtfs.Stop{
		Id:        "platform-no-parent",
		Type:      remoteGtfs.StopType_Platform,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	danglingCluster, ok := getClusterID(danglingPlatform)
	if !ok || danglingCluster.StationID != NoStationID {
		t.Fatalf("StopType_Platform without parent = (%+v, %v), want valid cluster with %q", danglingCluster, ok, NoStationID)
	}

	boardingUnderStationPlatform := remoteGtfs.Stop{
		Id:        "boarding-under-platform",
		Type:      remoteGtfs.StopType_BoardingArea,
		Parent:    &platform,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	boardingCluster, ok := getClusterID(boardingUnderStationPlatform)
	if !ok || boardingCluster.StationID != station.Id {
		t.Fatalf("BoardingArea under StopType_Platform = (%+v, %v), want valid cluster with %q", boardingCluster, ok, station.Id)
	}

	boardingUnderPlatformNoGrandparent := remoteGtfs.Stop{
		Id:        "boarding-no-grandparent",
		Type:      remoteGtfs.StopType_BoardingArea,
		Parent:    &danglingPlatform,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}
	noGrandparentCluster, ok := getClusterID(boardingUnderPlatformNoGrandparent)
	if !ok || noGrandparentCluster.StationID != NoStationID {
		t.Fatalf("BoardingArea under StopType_Platform without grandparent = (%+v, %v), want %q", noGrandparentCluster, ok, NoStationID)
	}

	if _, ok := getClusterID(remoteGtfs.Stop{
		Id:        "malformed-platform-child",
		Type:      remoteGtfs.StopType_Platform,
		Parent:    &danglingPlatform,
		Latitude:  floatPtr(testLat),
		Longitude: floatPtr(testLon),
	}); ok {
		t.Fatal("expected StopType_Platform whose parent is not a station to be rejected")
	}

	cycleA := remoteGtfs.Stop{Id: "cycle-a", Type: remoteGtfs.StopType_Platform, Latitude: floatPtr(testLat), Longitude: floatPtr(testLon)}
	cycleB := remoteGtfs.Stop{Id: "cycle-b", Type: remoteGtfs.StopType_Platform, Parent: &cycleA, Latitude: floatPtr(testLat), Longitude: floatPtr(testLon)}
	cycleA.Parent = &cycleB
	if _, ok := getClusterID(cycleA); ok {
		t.Fatal("expected cyclic parent_station hierarchy to be rejected without hanging")
	}
}

func TestGetClusterID_ParsedGTFSStationHierarchy(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA,Agency A,https://a.example,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_type\nR1,A,1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nWK,1,1,1,1,1,1,1,20260101,20261231\n",
		"trips.txt":    "route_id,service_id,trip_id\nR1,WK,T1\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
			"station-1,Union Station,38.8977,-77.0063,1,\n" +
			"plat-blank,Track A,38.8978,-77.0064,,station-1\n" +
			"plat-zero,Track B,38.8979,-77.0065,0,station-1\n" +
			"board-child,Bay 1,38.8979,-77.0065,4,plat-blank\n" +
			"standalone,Curb Stop,38.8900,-77.0300,0,\n" +
			"board-alone,Curb Bay,38.8901,-77.0301,4,standalone\n" +
			"cycle-1,Cycle One,38.8910,-77.0310,0,cycle-2\n" +
			"cycle-2,Cycle Two,38.8911,-77.0311,0,cycle-1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nT1,08:00:00,08:00:00,plat-blank,1\n",
	}
	for name, content := range files {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	staticData, err := remoteGtfs.ParseStatic(buf.Bytes(), remoteGtfs.ParseStaticOptions{})
	if err != nil {
		t.Fatalf("ParseStatic: %v", err)
	}
	byID := make(map[string]remoteGtfs.Stop, len(staticData.Stops))
	for _, stop := range staticData.Stops {
		byID[stop.Id] = stop
	}

	if got := byID["plat-blank"].Type; got != remoteGtfs.StopType_Platform {
		t.Fatalf("parsed plat-blank Type = %v, want %v", got, remoteGtfs.StopType_Platform)
	}
	if got := byID["plat-zero"].Type; got != remoteGtfs.StopType_Platform {
		t.Fatalf("parsed plat-zero Type = %v, want %v", got, remoteGtfs.StopType_Platform)
	}

	for _, id := range []string{"station-1", "plat-blank", "plat-zero", "board-child"} {
		cluster, ok := getClusterID(byID[id])
		if !ok {
			t.Fatalf("%s: expected valid cluster, got false", id)
		}
		if cluster.StationID != "station-1" {
			t.Fatalf("%s: StationID = %q, want station-1", id, cluster.StationID)
		}
	}

	for _, id := range []string{"standalone", "board-alone"} {
		cluster, ok := getClusterID(byID[id])
		if !ok {
			t.Fatalf("%s: expected valid cluster, got false", id)
		}
		if cluster.StationID != NoStationID {
			t.Fatalf("%s: StationID = %q, want %q", id, cluster.StationID, NoStationID)
		}
	}

	if _, ok := getClusterID(byID["cycle-1"]); ok {
		t.Fatal("expected parsed cyclic parent_station stop to be rejected cleanly")
	}
}
