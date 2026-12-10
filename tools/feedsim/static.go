package main

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// buildStaticGTFS writes a GTFS zip for the scenario, with the stops a phase
// adds. The service runs every day from 30 days before today to a year after,
// so the bundle never expires during a test. Files carry a fixed modification
// time so the same scenario on the same day yields the same bytes.
//
// gen is the scenario's bundle generation; see Simulator.noteStatic. It is
// written into feed_version once it is past 0, so a scenario whose bundle
// never changes serves the bytes it always has.
func buildStaticGTFS(s *Scenario, today time.Time, extra []Stop, gen int) ([]byte, error) {
	start := today.AddDate(0, 0, -30).Format("20060102")
	end := today.AddDate(1, 0, 0).Format("20060102")
	version := s.Name + "-" + today.Format("20060102")
	if gen > 0 {
		version += "-" + strconv.Itoa(gen)
	}

	files := []struct {
		name string
		rows [][]string
	}{
		{"agency.txt", [][]string{
			{"agency_id", "agency_name", "agency_url", "agency_timezone"},
			{s.Agency.ID, s.Agency.Name, orDefault(s.Agency.URL, "https://example.com"), s.Agency.Timezone},
		}},
		{"feed_info.txt", [][]string{
			{"feed_publisher_name", "feed_publisher_url", "feed_lang", "feed_start_date", "feed_end_date", "feed_version"},
			{"feedsim", "https://github.com/OneBusAway/watchdog", "en", start, end, version},
		}},
		{"calendar.txt", [][]string{
			{"service_id", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday", "start_date", "end_date"},
			{"ALL", "1", "1", "1", "1", "1", "1", "1", start, end},
		}},
		{"stops.txt", stopRows(s, extra)},
		{"routes.txt", routeRows(s)},
		{"trips.txt", tripRows(s)},
		{"stop_times.txt", stopTimeRows(s)},
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	modified := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, f := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: modified})
		if err != nil {
			return nil, err
		}
		cw := csv.NewWriter(w)
		if err := cw.WriteAll(f.rows); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func stopRows(s *Scenario, extra []Stop) [][]string {
	rows := [][]string{{"stop_id", "stop_name", "stop_lat", "stop_lon"}}
	for _, st := range append(append([]Stop{}, s.Stops...), extra...) {
		rows = append(rows, []string{st.ID, st.Name, ftoa(st.Lat), ftoa(st.Lon)})
	}
	return rows
}

func routeRows(s *Scenario) [][]string {
	rows := [][]string{{"route_id", "agency_id", "route_short_name", "route_long_name", "route_type"}}
	for _, r := range s.Routes {
		rows = append(rows, []string{r.ID, s.Agency.ID, r.ShortName, r.LongName, strconv.Itoa(r.Type)})
	}
	return rows
}

func tripRows(s *Scenario) [][]string {
	rows := [][]string{{"route_id", "service_id", "trip_id"}}
	for _, t := range s.Trips {
		rows = append(rows, []string{t.Route, "ALL", t.ID})
	}
	return rows
}

func stopTimeRows(s *Scenario) [][]string {
	rows := [][]string{{"trip_id", "arrival_time", "departure_time", "stop_id", "stop_sequence"}}
	for _, t := range s.Trips {
		startMin := tripStartMinutes(t)
		headway := t.Headway
		if headway <= 0 {
			headway = 5
		}
		for i, stopID := range t.Stops {
			hhmmss := gtfsTime(startMin + i*headway)
			rows = append(rows, []string{t.ID, hhmmss, hhmmss, stopID, strconv.Itoa(i + 1)})
		}
	}
	return rows
}

// tripStartMinutes parses Trip.Start ("HH:MM"), defaulting to 00:05.
func tripStartMinutes(t Trip) int {
	if t.Start == "" {
		return 5
	}
	parts := strings.SplitN(t.Start, ":", 2)
	h, _ := strconv.Atoi(parts[0])
	m := 0
	if len(parts) == 2 {
		m, _ = strconv.Atoi(parts[1])
	}
	return h*60 + m
}

func gtfsTime(minutes int) string {
	return fmt.Sprintf("%02d:%02d:00", minutes/60, minutes%60)
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', 6, 64) }

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
