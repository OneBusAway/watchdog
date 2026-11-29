# feedsim

feedsim serves simulated transit feeds so you can test a feed consumer without real agency credentials and without waiting for an incident. Each scenario is one agency with its own:

- static GTFS zip
- GTFS-Realtime vehicle positions and trip updates
- the OneBusAway REST API calls that consumers make: `current-time.json`, `metrics.json`, `vehicles-for-agency` and `v2/metadata.json`

A scenario has a timeline of **phases**. Switching phase changes what the feeds serve, for example a vehicle at 0,0, a stale timestamp, stops that OBA reports as unmatched, or an endpoint that answers 500.

## Run it

```sh
go run ./tools/feedsim -scenarios tools/feedsim/scenarios
```

Or with Docker, built from the repository root:

```sh
docker build -f tools/feedsim/Dockerfile -t feedsim .
docker run -p 8080:8080 feedsim
```

Open <http://localhost:8080/> to see every scenario and switch phases.

## Feed URLs

A request picks its scenario in one of two ways:

- **By path prefix:** `http://localhost:8080/s/{scenario}/...`
- **By the first label of the hostname:** `http://{scenario}.sim:8080/...`. The Docker test stack gives feedsim one network alias per scenario. Use this for consumers that build URLs by appending paths to a base URL, as OBA clients do.

| Path | Serves |
|---|---|
| `/gtfs.zip` | Static GTFS, valid from 30 days ago to a year from now |
| `/vehicle-positions.pb` | GTFS-RT vehicle positions, `FULL_DATASET` |
| `/trip-updates.pb` | GTFS-RT trip updates, one per vehicle |
| `/api/where/current-time.json` | OBA current time |
| `/api/where/metrics.json` | OBA metrics, with the phase's unmatched stops and trips |
| `/api/where/vehicles-for-agency/{id}.json` | OBA vehicle list |
| `/api/v2/metadata.json` | `404`, like a backend without static-hash metadata |

API keys and GTFS-RT auth headers are accepted and ignored.

## Control API

| Request | Effect |
|---|---|
| `GET /_sim/scenarios` | Every scenario: current phase, phases, request counts per endpoint |
| `GET /_sim/scenarios/{name}` | One scenario |
| `POST /_sim/scenarios/{name}/phase` with `{"phase": "faulty"}` | Switch phase |
| `POST /_sim/scenarios/{name}/reset` | Back to the first phase, counters cleared |

```sh
curl -X POST localhost:8080/_sim/scenarios/vehicle-anomalies/phase -d '{"phase":"faulty"}'
```

## Scenario files

Every `*.yaml` file in the scenarios directory is one scenario. Unknown fields are rejected, so typos fail at startup.

```yaml
name: vehicle-anomalies            # defaults to the file name
description: ...
agency: {id: sim, name: Sim Transit, timezone: America/Los_Angeles}
stops:
  - {id: S1, name: First Ave, lat: 47.6000, lon: -122.3300}
routes:
  - {id: R1, short_name: "1", long_name: Downtown Loop, type: 3}
trips:                             # each runs daily; start defaults to 00:05, 5 min between stops
  - {id: T1, route: R1, stops: [S1, S2, S3], start: "06:00", headway_minutes: 5}
vehicles:                          # the healthy baseline
  - {id: V1, trip: T1, lat: 47.602, lon: -122.332, status: IN_TRANSIT_TO, stop: S2}
phases:
  - name: healthy                  # the first phase is where every scenario starts
  - name: faulty
    hold: 2m                       # optional: auto-advance after 2 minutes
    vehicles:                      # only what differs from the baseline
      V1: {lat: 0, lon: 0}
      V2: {timestamp_offset: -10m}
      V3: {absent: true}
    oba:
      unmatched_stops: [S2, GHOST]
      unmatched_trips: [T2]
    faults:
      vehicle_positions: {status: 500}
```

Vehicle fields a phase can change: `lat`, `lon`, `status` (`INCOMING_AT`, `STOPPED_AT`, `IN_TRANSIT_TO`), `stop`, `timestamp_offset`, `no_position` and `absent`.

Faults can be set for `vehicle_positions`, `trip_updates`, `oba` and `static`:

| Fault | Effect |
|---|---|
| `status: 503` | Answer with that HTTP status |
| `body: empty` | `200` with an empty body |
| `body: truncated` | `200` with the first half of the body |
| `body: garbage` | `200` with a body that is not valid |
| `delay: 20s` | Wait before answering |
| `header_timestamp_offset: -15m` | Shift the GTFS-RT header timestamp |

## Included scenarios

| Scenario | Phases |
|---|---|
| `baseline` | `healthy` |
| `vehicle-anomalies` | `healthy`, `faulty` (`invalid_coordinate`, `stale_source_timestamp`, `stopped_out_of_bounds`), `recovered` |
| `unmatched` | `healthy`, `reporting` (stops S2 and GHOST, trip T2), `cleared` |
| `feed-outage` | `healthy`, `vehicle-positions-500`, `vehicle-positions-garbage`, `stale-header`, `oba-down` |

## Scope

feedsim lives in the Watchdog repository for now, but it imports nothing from Watchdog. Its only dependencies are `go-gtfs`'s protobuf types and `yaml.v3`, so it can move to its own repository unchanged.
