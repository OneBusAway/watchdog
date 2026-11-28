# End-to-end tests

These tests run Watchdog against simulated feeds and check what its investigation API returns. The stack has three services:

- **feedsim** ([`tools/feedsim`](../../tools/feedsim/README.md)) serves one fake OBA server per scenario.
- **Watchdog** collects from those servers every 5 seconds.
- **PostgreSQL** is a throwaway database.

The runner switches scenarios between phases, for example healthy → faulty → recovered, and checks the API responses against the expectations in `cases/*.yaml`.

## Run

```sh
make e2e          # build and start the stack, then run every case
make e2e-logs     # follow Watchdog and feedsim logs
make e2e-down     # stop the stack and discard the database
```

The stack stays up after `make e2e` so you can inspect it:

- Watchdog: <http://127.0.0.1:4100>, token `e2e-test-token`
- feedsim UI: <http://127.0.0.1:8090/>

```sh
curl -H 'Authorization: Bearer e2e-test-token' 'http://127.0.0.1:4100/v1/vehicle-anomaly-episodes?status=open'
```

Run one case, with every check logged:

```sh
cd test/e2e && go test -tags=e2e -count=1 -v -run 'TestCases/vehicle-anomalies' .
```

The last response of every check is saved in `test/e2e/out/{case}/`, which is git-ignored.

## Cases

| Case | Scenario | Covers |
|---|---|---|
| `api-basics` | `baseline` | E01–E05, E30–E32, E34–E37, E39–E41, auth (`401`), `400` and `404` errors |
| `vehicle-anomalies` | `vehicle-anomalies` | E06, E07, E21–E29, E33, E41. All three anomaly types open, then close with the matching reason |
| `unmatched-stops` | `unmatched` | E08–E10, E14–E16, E20, E38, E41. One stop in the static bundle, one not |
| `unmatched-trips` | `unmatched` | E11, E17. Pending [#157](https://github.com/OneBusAway/watchdog/issues/157): Watchdog does not record unmatched trips yet |

Cases on different scenarios run in parallel. Cases that share a scenario run one at a time.

## Writing a case

```yaml
name: Vehicle anomaly episodes open on a fault and close on recovery
scenario: vehicle-anomalies        # the feedsim scenario this case drives
pending: "OneBusAway/watchdog#157" # optional: failures are skipped; a pass is an error
steps:
  - name: faulty
    phase: faulty                  # feedsim phase to switch to before the checks
    checks:
      - name: one open episode per anomaly
        get: /v1/vehicle-anomaly-episodes?server_id={server_id}&status=open
        within: 30s                # retry until it passes; the default is 30s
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
- The image's `HEALTHCHECK` uses `wget --spider`, which sends `HEAD`, and `/v1/healthcheck` answers `HEAD` with `405`. This stack's compose file overrides the check to use `GET`.
