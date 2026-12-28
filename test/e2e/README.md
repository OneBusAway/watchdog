# End-to-end tests

These tests run Watchdog against simulated feeds and check what its investigation API returns. The stack has three services:

- **feedsim** ([`tools/feedsim`](../../tools/feedsim/README.md)) serves one fake OBA server per scenario.
- **Watchdog** collects from those servers every 5 seconds. It reads its configuration, [`watchdog-config.json`](watchdog-config.json), from feedsim with `--config-url` and re-reads it every minute, so a scenario can leave it during a run.
- **PostgreSQL** is a throwaway database.

The runner switches scenarios between phases, for example healthy → faulty → recovered, and checks the API responses against the expectations in `cases/*.yaml`.

## Run

```sh
make e2e          # build and start the stack, then run every case
make e2e-logs     # follow Watchdog and feedsim logs
make e2e-down     # stop the stack and discard the database
```

CI runs `make e2e` in the End-to-End Tests job on every pull request and every push to `main`. When it fails, the job uploads the containers' logs and `test/e2e/out/` as an artifact, so a failure can be diagnosed without running it again.

The stack stays up after `make e2e` so you can inspect it:

- Watchdog: <http://127.0.0.1:4100>, token `e2e-test-token`
- feedsim UI: <http://127.0.0.1:8090/>

```sh
curl -H 'Authorization: Bearer e2e-test-token' 'http://127.0.0.1:4100/v1/vehicle-anomaly-episodes?status=open'
```

Run one case, with every check logged:

```sh
cd test/e2e && go test -tags=e2e -count=1 -v -run 'TestCases/vehicle-anomalies'
```

The last response of every check is saved in `test/e2e/out/{case}/`, which is git-ignored.

## Cases

| Case | Scenario | Covers |
|---|---|---|
| `api-basics` | `baseline` | E01–E05, E30–E32, E34–E37, E39–E41, auth (`401`), `400` and `404` errors |
| `vehicle-anomalies` | `vehicle-anomalies` | E06, E07, E21–E29, E33, E41. All four anomaly types open, then close with the matching reason |
| `unmatched-stops` | `unmatched` | E08–E10, E14–E16, E20, E38, E41. Three stops in the static bundle, two of them in one cluster, and one not in it |
| `agency-mode` | `agency-mode` | E14, E15, E24–E26. The only scenario Watchdog collects in agency mode, with `agency_id` in its configuration. Every other scenario is configured without it, so Watchdog collects it in server mode. A vehicle anomaly and an unmatched stop open and close, attributed to the configured agency |
| `feed-outage` | `feed-outage` | E14, E15, E24, E25. A vehicle anomaly and an unmatched stop stay open while the vehicle positions feed answers 500, garbage, an empty body or half the feed, while it answers only after Watchdog gives up, while OBA answers 503, and while the feed header is 15 minutes old, then close after recovery. A stale header opens no `stale_source_timestamp` episode, since Watchdog judges staleness from each vehicle's own timestamp |
| `unmatched-stops-unlisted` | `unmatched` | E14, E15, E20, E41. When OBA stops listing the agency in `metrics.json`, its open unmatched stops close as `agency_unlisted`, against the last response that listed it |
| `unmatched-trips` | `unmatched` | E11, E17 |
| `config-removal` | `config-removal` | E03, E14, E15, E24, E25. When the scenario leaves Watchdog's configuration, its open vehicle anomaly closes as `feed_removed` and its open unmatched stop as `agency_removed`. When it comes back, nothing reopens. Its steps wait up to 90 seconds, since Watchdog re-reads its configuration every minute |
| `static-change` | `static-change` | E14–E16, E34, E35. GHOST opens as unmatched with `static_stop_found: false`. When the static GTFS adds it, Watchdog publishes a new static version and GHOST's episode gets a static context from it with `static_stop_found: true`. When GHOST is taken out again, Watchdog publishes another version, so the next run starts without it. Watchdog downloads a changed bundle once its hash has held for 90 seconds, so the version checks wait up to 180 seconds |
| `vehicle-departures` | `vehicle-departures` | E24–E26. An episode closes as `not_present_in_full_dataset` when its vehicle leaves the feed, and as `no_longer_stopped_at_stop` when the vehicle leaves its stop while still outside the bounding box |

Cases on different scenarios run in parallel. Cases that share a scenario run one at a time.

A new scenario needs a hostname alias for feedsim in `docker-compose.yml` and an entry in `watchdog-config.json`. feedsim reads that file only when it starts, so run `make e2e-down` before the next `make e2e`.

## Writing a case

```yaml
name: Vehicle anomaly episodes open on a fault and close on recovery
scenario: vehicle-anomalies        # the feedsim scenario this case drives
pending: "OneBusAway/watchdog#157" # optional: failures are skipped; a pass is an error
independent_steps: false           # optional: true keeps running the later steps after a failing step; see below
runs_alone: false                  # optional: true runs this scenario on its own, before the parallel ones; see below
steps:
  - name: faulty
    phase: faulty                  # feedsim phase to switch to before the checks; see below
    collect_within: 30s            # how long to wait for Watchdog to fetch the phase; the default is 30s; only on a step with phase
    client_gave_up: [vehicle_positions] # optional: fail unless Watchdog gave up on these resources during an injected delay; only on a step with phase
    skip_completed_collection: false # optional: true doesn't wait for a completed collection; only on a step with phase; see below
    checks:
      - name: one open episode per anomaly
        get: /v1/vehicle-anomaly-episodes?server_id={server_id}&status=open
        within: 30s                # processing timeout: retry until it passes; the default is 30s
        stays_for_collections: 3   # optional: once it passes, repeat it after each of the next 3 collections; only on a step with phase
        auth: token                # token (default), none or wrong
        expect:
          status: 200              # default 200
          headers: {Content-Type: application/json}   # substring match
          body:
            - {path: items, count: 3}
            - {path: items, contains: {anomaly_type: invalid_coordinate, vehicle_id: V1}}
            - {path: "items[vehicle_id=V1].status", equals: open}
        save:                      # values for later checks: {invalid_episode}
          invalid_episode: "items[vehicle_id=V1].links.self"
```

Each case starts by resetting its scenario to the first phase.

**Phases and collection:** Watchdog fetches from feedsim on its own schedule, so after a switch the runner can't assume Watchdog has seen the new phase. A step with `phase` therefore starts a new activation with its own ID, and waits until feedsim reports that Watchdog has been served every resource the phase lists in `requires` (see the [feedsim README](../../tools/feedsim/README.md#activations-and-request-tracking)). Only then do its checks run. A step without `phase` doesn't wait, since nothing changed.

Collection only proves that Watchdog received the data. So the step then reads `watchdog_collection_last_completed_timestamp_seconds` from Watchdog's `/metrics`, and waits until it is in a later second than the time feedsim served the last required resource. Watchdog sets that gauge when a collection cycle has fetched, processed and written to the database every configured server. A cycle that completed after the serve started after it, so once it has completed, Watchdog has processed the phase's data. Only then do the checks run.

The runner asks `/metrics` for the gauge by name, which makes Watchdog read it for that request instead of serving the copy it caches for 10 seconds.

What a completed collection doesn't prove:

- Work Watchdog does outside the collection cycle, such as downloading a static bundle, may still be running. The checks still retry until their result appears.
- A cycle cut short by its deadline doesn't move the gauge. A phase that makes every cycle run into the deadline, such as `feed-outage`'s `vehicle-positions-slow`, never completes a collection, so its step sets `skip_completed_collection: true` and says what shows Watchdog processed the phase instead.
- The gauge covers every server, so the wait ends only once the cycle has collected every scenario's server, not just the case's own. While a phase cuts every cycle short, no case could see its collection complete, so a case with such a phase sets `runs_alone: true`: its scenario runs on its own, before the scenarios that run in parallel. Once the wait is per server ([#588](https://github.com/OneBusAway/watchdog/issues/588)), this is no longer needed.

**Failures:** a failure usually brings others with it, so the runner keeps them out of the way:

- A check that uses a value a failed check should have saved is skipped, since it could only fail too. Checks that don't depend on the failure still run.
- After a step with a failure, the case stops. Later steps build on earlier ones, through saved values and because a recovered phase checks what the faulty phase opened. They're listed as not run.
- A case whose steps don't build on each other can set `independent_steps: true`, and its later steps still run after a failing step. Checks that use a value a failed check should have saved are still skipped. `api-basics` sets it, since each of its steps checks another part of the API on the same healthy phase. Leave it out for a case that moves through phases.
- If feedsim fails to switch a phase, the error is recorded as a failure of that step and the case stops, even with `independent_steps`, since the next steps need feedsim too. The report still lists every failure from before it.
- A case that stops early, or a case with `independent_steps` that had a failing step, resets its scenario to the first phase and waits for two collections, so the episodes its last phase opened are closed before the next case on the scenario starts. Without that, the next case would see them close during its own time window.
- Other cases keep running.

The report lists the failures first, then what was skipped and what was not run.

**Timeouts:** each stage of a step has its own timeout, and a failure says which one ran out:

| Timeout | Set with | Default | A failure means |
|---|---|---|---|
| Collection | `collect_within` on the step | 30s | Watchdog didn't fetch every required resource in time. The failure lists each one with its state, and for failed ones the last status and error |
| Completed collection | fixed | 30s | Watchdog fetched the phase but reported no collection completed after it. The failure gives the last completed collection, or why the runner couldn't read it. A cycle's deadline is twice the 5-second interval, so the cycle that fetched the phase and the next one both end within this |
| Processing | `within` on the check | 30s | Watchdog completed a collection after the phase, but the expected result didn't appear. It starts once the wait for a completed collection is done, and the failure says how long both stages took |

Every request the runner sends to Watchdog or feedsim also has a timeout of 10 seconds, so a server that stops answering fails the check or the case with an error that names the request, rather than hanging the suite. A check whose last request got no answer at all fails as `no response`.

The collection and completed-collection timeouts are never extended. When the processing timeout runs out, the check gets one extension of the same length, with the phase still active, since a completed collection doesn't cover work outside the cycle, and a step can skip that wait. A check that passes only after the extension doesn't fail the suite, but it's reported as slow, so a regression that makes Watchdog slower still shows up: the test log marks it, and `make e2e` lists every slow check at the end of the run. Pending cases don't get the extension, since they're expected to fail.

A check that still gets the wrong HTTP status when its processing timeout runs out fails as `wrong status`, without the extension. The status depends on the request, such as its token, its parameters or whether the record exists, not on how far Watchdog has processed the phase, so waiting longer wouldn't change it.

Leave out the package argument when you run `go test` yourself, as in the commands above. With one, `go test` hides the list of slow checks when every case passes.

**Lasting states:** one passing check only says what Watchdog reported at that moment. An episode could open on the next collection, after the case has moved on. For a state that has to last, such as a healthy phase with no open episodes, set `stays_for_collections` on the check. Once it passes, the runner repeats it each time Watchdog fetches the phase again, until the given number of later collections has been processed, and fails as `didn't stay` if it stops passing. It counts collections from feedsim's request counts, so it only works on a step that switches phase.

**Paths:** dot-separated, for example `items.0.status`. `items[vehicle_id=V1]` picks the first item whose field has that value. An empty path is the whole body.

**Assertions:**

| Assertion | Passes when |
|---|---|
| `equals` | The value equals this |
| `null` / `not_null` | The value is, or is not, null |
| `exists` | The path is present (`true`) or absent (`false`) |
| `matches` | The value matches this regular expression |
| `count` / `min_count` | The list has exactly, or at least, this many items |
| `contains` / `not_contains` | Some item, or no item, has all these fields |

**Variables:**

| Variable | Value |
|---|---|
| `{server_id}`, `{agency_id}` | The scenario's IDs in Watchdog |
| `{base_url}` | The scenario's base URL as Watchdog sees it |
| `{case_start}` | When the case started |
| `{now}`, `{hour_ago}`, `{hour_ahead}` | Set at the start of each step |
| Anything under `save` | The value saved by an earlier check |

A value that is exactly one numeric variable, such as `"{agency_id}"`, compares as a number.

Watchdog keeps history between runs until `make e2e-down`. To stay independent of earlier runs, a case can filter on `opened_from={case_start}&opened_to={hour_ahead}`, or start from a healthy phase that closes whatever was left open.

## Notes

- Watchdog writes to the database only on a tick where an episode opens, changes or closes. A healthy agency therefore has no vehicles, vehicle-position endpoints or responses in the API.
