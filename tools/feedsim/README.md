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

`-consumer-config file.json` makes feedsim serve a consumer's list of servers, so a scenario can leave it during a run; see [Consumer configuration](#consumer-configuration).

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
| `/api/v2/metadata.json` | `staticGtfsHash`: the SHA-256 of the `gtfs.zip` the current phase serves; see [Static bundle changes](#static-bundle-changes) |

API keys and GTFS-RT auth headers are accepted and ignored.

## Control API

| Request | Effect |
|---|---|
| `GET /_sim/scenarios` | Every scenario: current phase and activation ID, phases with their `requires`, request counts per endpoint |
| `GET /_sim/scenarios/{name}` | One scenario |
| `POST /_sim/scenarios/{name}/phase` with `{"phase": "faulty"}` | Switch phase |
| `POST /_sim/scenarios/{name}/reset` | Back to the first phase, counters cleared |
| `GET /_sim/scenarios/{name}/requests` | What the current activation has served; see [Waiting for requests](#waiting-for-requests) |
| `GET /_sim/consumer-config.json` | The consumer configuration, without the scenarios whose phase sets `configured: false`; see [Consumer configuration](#consumer-configuration) |

```sh
curl -X POST localhost:8080/_sim/scenarios/vehicle-anomalies/phase -d '{"phase":"faulty","activation_id":"run-1-faulty"}'
```

## Activations and request tracking

Every phase switch, reset or `hold` transition starts a new **activation**, even when the phase stays the same. Both POST requests take an optional `activation_id` to name it. Without one, feedsim generates an ID that starts with `feedsim-`, and that prefix is refused in an `activation_id` you choose, so your IDs can't collide with generated ones. A test that chooses its own IDs can tell one visit to a phase from another.

Both requests take their fields, `phase` and `activation_id`, in a JSON body, in the query string, or split between them. When a field is in both, the query string wins.

For each activation, feedsim records what happened to every resource a consumer requested:

| State | Meaning |
|---|---|
| `pending` | Not requested yet in this activation |
| `served` | Served as the phase defines and fully written. An injected fault counts, because it's what the phase is meant to serve, and so does a client giving up during an injected `delay` |
| `failed` | feedsim couldn't serve what the phase defines: its own error, or a response that couldn't be fully written |

A resource stays `served` once any of its requests was served. Each one also keeps its number of requests, the last status, the last error and the time of the last request.

A request is recorded against the activation that was current when it arrived. If the phase changes while it's in flight, it still counts for the old activation, since that's the data it carried.

The resources are `vehicle_positions`, `trip_updates`, `static`, `oba_current_time`, `oba_metrics`, `oba_vehicles`, `oba_metadata` and `consumer_config`. Each OBA call is its own resource. The request counts in the scenario state still use the older endpoint names, with one `oba` count for every OBA call.

### Waiting for requests

`GET /_sim/scenarios/{name}/requests` returns the current activation's tracking:

```json
{
  "scenario": "vehicle-anomalies",
  "activation_id": "run-1-faulty",
  "phase": "faulty",
  "version": 7,
  "requires": ["vehicle_positions"],
  "complete": true,
  "resources": {
    "vehicle_positions": {"state": "served", "requests": 1, "last_status": 200, "last_at": "..."},
    "oba_metrics": {"state": "pending", "requests": 0, "last_at": "0001-01-01T00:00:00Z"}
  }
}
```

`resources` lists every resource, pending ones included. `complete` is true once every resource in `requires` is `served`.

| Query | Effect |
|---|---|
| `activation_id=run-1-faulty` | Answer `409`, with the current `activation_id`, if that isn't the current activation |
| `version=7&wait=10s` | Long polling: hold the request while the status is still at version 7, until it changes or 10 seconds pass, then answer with the current status. `wait` is capped at 30 seconds |

`version` moves on with every request recorded for the current activation and with every new activation, so a held request also returns when the phase changes. Without `version` and `wait`, the answer comes at once.

```sh
curl 'localhost:8080/_sim/scenarios/vehicle-anomalies/requests?activation_id=run-1-faulty&version=7&wait=10s'
```

## Scenario files

Every `*.yaml` file in the scenarios directory is one scenario. Unknown fields are rejected, so typos fail at startup.

```yaml
name: vehicle-anomalies            # defaults to the file name
description: ...
requires: [vehicle_positions]      # what a consumer must fetch in each phase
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
    requires: [vehicle_positions, oba_metrics]   # optional: overrides the scenario's list
    vehicles:                      # only what differs from the baseline
      V1: {lat: 0, lon: 0}
      V2: {timestamp_offset: -10m}
      V3: {absent: true}
    oba:
      unmatched_stops: [S2, GHOST]
      unmatched_trips: [T2]
    faults:
      vehicle_positions: {status: 500}
    static_stops:                  # optional: stops this phase adds to the static GTFS
      - {id: GHOST, name: Ghost Stop, lat: 47.607, lon: -122.337}
  - name: removed
    configured: false              # optional: leave the scenario out of the consumer configuration
    requires: [consumer_config]
```

`requires` lists the resources a consumer has to fetch in a phase before a test can check it. Every phase needs one, set on the phase or inherited from the scenario, and feedsim refuses to start without it. Only resources a consumer fetches on every collection, or re-reads on a schedule, can be listed: `vehicle_positions`, `oba_current_time`, `oba_metrics`, `oba_vehicles` and `consumer_config`. The static feed and `oba_metadata` are fetched at startup and on refreshes, and Watchdog doesn't fetch trip updates, so waiting for them would never end. A phase that injects a fault requires the resource it breaks, since the error is what the consumer is meant to see.

Vehicle fields a phase can change: `lat`, `lon`, `status` (`INCOMING_AT`, `STOPPED_AT`, `IN_TRANSIT_TO`), `stop`, `timestamp_offset` (negative for an old timestamp, positive for one in the future), `no_position` and `absent`.

A vehicle's `stop` must be on its trip, in the baseline and in every phase, and feedsim refuses to start otherwise. The feed sends the stop's position in the trip as `current_stop_sequence`, the same number as in `stop_times.txt`, so a vehicle's trip, stop and sequence always agree and a scenario only tests the anomaly it injects.

OBA fields a phase can set: `unmatched_stops` and `unmatched_trips`, the IDs `metrics.json` reports as unmatched, and `agency_listed`. With `agency_listed: false`, `metrics.json` leaves the agency out, as OBA does when it stops serving it: out of `agencyIDs` and out of every per-agency count and list. It defaults to `true`.

Faults can be set for `vehicle_positions`, `trip_updates`, `oba` and `static`:

| Fault | Effect |
|---|---|
| `status: 503` | Answer with that HTTP status |
| `body: empty` | `200` with an empty body |
| `body: truncated` | `200` with the first half of the body |
| `body: garbage` | `200` with a body that is not valid |
| `delay: 20s` | Wait before answering |
| `header_timestamp_offset: -15m` | Shift the GTFS-RT header timestamp |

## Consumer configuration

A consumer that reads its list of servers from a URL, as Watchdog does with `--config-url`, has to handle a server leaving the list while it runs. To test that, start feedsim with `-consumer-config` and point the consumer at `/_sim/consumer-config.json`:

```sh
go run ./tools/feedsim -scenarios tools/feedsim/scenarios -consumer-config test/e2e/watchdog-config.json
```

The file is a JSON array of objects, one per server. feedsim serves it as it is, except that it leaves out every entry whose scenario's current phase sets `configured: false`. An entry belongs to the scenario its `oba_base_url` selects by hostname, as a feed request does. An entry without one, or whose hostname isn't a scenario, is always served.

Each request is tracked as `consumer_config`, for every scenario's current activation, since the file describes all of them. A phase that sets `configured: false` can only require `consumer_config`: the consumer stops fetching a server it no longer has, so the configuration without it is the only thing to wait for.

feedsim refuses to start without `-consumer-config` when a phase sets `configured: false` or requires `consumer_config`, since the phase would change nothing or wait forever.

## Static bundle changes

A phase can add stops to the scenario's static GTFS with `static_stops`. Switching to it changes the zip and the hash `metadata.json` reports, so a consumer that compares that hash with its own copy, as Watchdog does, downloads the new bundle. A stop in `static_stops` must not already be in the scenario.

Every change of bundle, in either direction, gets a hash the consumer hasn't seen. A consumer such as Watchdog treats a backend that goes back to a hash it has replaced as behind, and keeps its newer bundle. So feedsim counts the changes of each scenario's bundle, and once that count is past zero, writes it into `feed_version`. A phase with the same `static_stops` as the one before keeps the bundle as it is, and a scenario without `static_stops` always serves the same bytes on the same day.

## Included scenarios

| Scenario | Phases |
|---|---|
| `agency-mode` | `healthy`, `faulty` (`invalid_coordinate`, stop S2 unmatched), `recovered`. The E2E stack configures it in agency mode |
| `baseline` | `healthy` |
| `vehicle-anomalies` | `healthy`, `faulty` (`invalid_coordinate`, `stale_source_timestamp`, `stopped_out_of_bounds`, `invalid_timestamp`), `recovered` |
| `unmatched` | `healthy`, `reporting` (stops S2, S3, S4 and GHOST, trip T2), `cleared`, `unlisted` (the agency is left out of `metrics.json`) |
| `feed-outage` | `healthy`, `incident` (V1 at 0,0, stop S2 unmatched), then the incident continues with `vehicle-positions-500`, `vehicle-positions-garbage`, `vehicle-positions-empty`, `vehicle-positions-truncated`, `vehicle-positions-slow` (20-second delay), `stale-header` and `oba-down` |
| `vehicle-departures` | `healthy`, `faulty` (`invalid_coordinate`, `stopped_out_of_bounds`), `departed` (V1 leaves the feed, V3 leaves its stop while still out of bounds), `recovered` |
| `config-removal` | `healthy`, `incident` (V1 at 0,0, stop S2 unmatched), `removed` (the incident continues, and the scenario leaves the consumer configuration), `restored` (back in the configuration, healthy). Needs `-consumer-config` |
| `static-change` | `healthy`, `reporting` (stop GHOST unmatched, not in the static GTFS), `ghost-unavailable` (GHOST still reported, and metadata.json reports a bundle that adds it under another name, but every static GTFS download fails), `ghost-added` (GHOST still reported, and the static GTFS adds it), `cleared` (GHOST no longer reported, and the static GTFS is back to the scenario's stops) |

## Scope

feedsim lives in the Watchdog repository for now, but it imports nothing from Watchdog. Its only dependencies are `go-gtfs`'s protobuf types and `yaml.v3`, so it can move to its own repository unchanged.
