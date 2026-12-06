package main

import (
	"testing"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"google.golang.org/protobuf/proto"
)

// TestFeedOutageBrokenBodiesDontDecode checks that the empty and truncated
// vehicle positions of feed-outage fail to decode as GTFS-RT. The E2E case
// relies on it: it checks that a consumer keeps its episodes open through a
// failed fetch. A body that decoded would be a smaller feed instead, which a
// consumer can't tell from vehicles leaving. A truncation that ends between
// two entities does decode, so a change to the scenario could make this one
// valid without anyone noticing.
func TestFeedOutageBrokenBodiesDontDecode(t *testing.T) {
	_, srv := newTestSim(t)
	feed := srv.URL + "/s/feed-outage/vehicle-positions.pb"

	setPhase(t, srv, "feed-outage", "incident")
	_, full := get(t, feed)
	var msg gtfsrt.FeedMessage
	if err := proto.Unmarshal(full, &msg); err != nil || len(msg.Entity) == 0 {
		t.Fatalf("incident: the full feed should decode with vehicles: %v, %d entities", err, len(msg.Entity))
	}

	for _, phase := range []string{"vehicle-positions-empty", "vehicle-positions-truncated"} {
		setPhase(t, srv, "feed-outage", phase)
		status, body := get(t, feed)
		if status != 200 {
			t.Fatalf("%s: status %d, want 200", phase, status)
		}
		var msg gtfsrt.FeedMessage
		if err := proto.Unmarshal(body, &msg); err == nil {
			t.Errorf("%s: the %d-byte body decodes as a feed with %d entities; it should fail to decode", phase, len(body), len(msg.Entity))
		}
	}
}
