package main

import (
	"sort"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"google.golang.org/protobuf/proto"
)

// vehicleView is one vehicle as the current phase shows it.
type vehicleView struct {
	Vehicle
	state VehicleState
}

// currentVehicles applies the phase's overrides to the baseline vehicles and
// drops absent ones, in a stable order.
func currentVehicles(s *Scenario, p *Phase) []vehicleView {
	out := make([]vehicleView, 0, len(s.Vehicles))
	for _, v := range s.Vehicles {
		st := v.VehicleState.merge(p.Vehicles[v.ID])
		if st.Absent != nil && *st.Absent {
			continue
		}
		out = append(out, vehicleView{Vehicle: v, state: st})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func feedHeader(now time.Time, f Fault) *gtfsrt.FeedHeader {
	return &gtfsrt.FeedHeader{
		GtfsRealtimeVersion: proto.String("2.0"),
		Incrementality:      gtfsrt.FeedHeader_FULL_DATASET.Enum(),
		Timestamp:           proto.Uint64(uint64(now.Add(f.HeaderTimestampOffset.D()).Unix())),
	}
}

func buildVehiclePositions(s *Scenario, p *Phase, now time.Time) ([]byte, error) {
	loc, _ := time.LoadLocation(s.Agency.Timezone)
	startDate := now.In(loc).Format("20060102")
	msg := &gtfsrt.FeedMessage{Header: feedHeader(now, p.Faults.VehiclePositions)}
	for _, v := range currentVehicles(s, p) {
		trip := s.trip(v.Trip)
		ts := now
		if v.state.TimestampOffset != nil {
			ts = now.Add(v.state.TimestampOffset.D())
		}
		vp := &gtfsrt.VehiclePosition{
			Trip: &gtfsrt.TripDescriptor{
				TripId:    proto.String(trip.ID),
				RouteId:   proto.String(trip.Route),
				StartDate: proto.String(startDate),
			},
			Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String(v.ID)},
			Timestamp: proto.Uint64(uint64(ts.Unix())),
		}
		if v.state.NoPosition == nil || !*v.state.NoPosition {
			vp.Position = &gtfsrt.Position{
				Latitude:  proto.Float32(float32(*v.state.Lat)),
				Longitude: proto.Float32(float32(*v.state.Lon)),
			}
		}
		if v.state.Status != nil {
			if code, ok := gtfsrt.VehiclePosition_VehicleStopStatus_value[*v.state.Status]; ok {
				vp.CurrentStatus = gtfsrt.VehiclePosition_VehicleStopStatus(code).Enum()
			}
		}
		if v.state.Stop != nil {
			vp.StopId = proto.String(*v.state.Stop)
			// The sequence is the stop's position in the trip, as in
			// stop_times.txt, so the vehicle's trip, stop and sequence agree.
			// validate makes sure the stop is on the trip.
			if seq := trip.stopSequence(*v.state.Stop); seq > 0 {
				vp.CurrentStopSequence = proto.Uint32(uint32(seq))
			}
		}
		msg.Entity = append(msg.Entity, &gtfsrt.FeedEntity{Id: proto.String("vehicle-" + v.ID), Vehicle: vp})
	}
	return proto.Marshal(msg)
}

// buildTripUpdates sends one on-time update per vehicle's trip.
func buildTripUpdates(s *Scenario, p *Phase, now time.Time) ([]byte, error) {
	loc, _ := time.LoadLocation(s.Agency.Timezone)
	startDate := now.In(loc).Format("20060102")
	msg := &gtfsrt.FeedMessage{Header: feedHeader(now, p.Faults.TripUpdates)}
	for _, v := range currentVehicles(s, p) {
		trip := s.trip(v.Trip)
		msg.Entity = append(msg.Entity, &gtfsrt.FeedEntity{
			Id: proto.String("trip-" + trip.ID),
			TripUpdate: &gtfsrt.TripUpdate{
				Trip: &gtfsrt.TripDescriptor{
					TripId:    proto.String(trip.ID),
					RouteId:   proto.String(trip.Route),
					StartDate: proto.String(startDate),
				},
				Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String(v.ID)},
				Timestamp: proto.Uint64(uint64(now.Unix())),
				StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{{
					StopSequence: proto.Uint32(1),
					Arrival:      &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(0)},
				}},
			},
		})
	}
	return proto.Marshal(msg)
}
