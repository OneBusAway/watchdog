# Watchdog Investigation REST API

**Status:** All 41 endpoints are served. The routes are registered in `internal/investigation/routes.go`.
**Builds on:** [ADR 0001](adr/0001-durable-historical-investigation-storage.md) and the [historical investigation schema](historical-investigation-schema.md).

This document defines the read-only HTTP API that investigators and OBACloud use to query Watchdog's PostgreSQL investigation history. Section 1 lists every supported endpoint. Section 2 defines the investigation use cases and the questions the stored data can answer. Section 3 defines the conventions all endpoints follow, and Section 4 describes each endpoint. Resource and URI design follows the REST API Design Rulebook (chapters 1–4).

---

## 1. Supported endpoints

The investigation API consists of **exactly the 41 endpoints listed in this section**:

- Every endpoint supports `GET` and `HEAD` and returns JSON.
- The API is read-only. It has no endpoint that creates, changes or deletes data.
- A path that is not listed here is not part of the API and returns `404 Not Found`. A method other than `GET`, `HEAD` or `OPTIONS` returns `405 Method Not Allowed`.
- Every endpoint requires a bearer token and is available only when the investigation database is enabled (see [Section 3](#3-conventions)).

Each endpoint has a stable identifier (E01–E41). [Section 2](#2-investigation-use-cases) explains which investigations the endpoints support, [Section 3](#3-conventions) defines the rules common to all of them, and [Section 4](#4-endpoint-reference) describes each endpoint in detail.

**Entry point**

| ID | Endpoint | Returns | Use cases |
|---|---|---|---|
| E01 | `GET /v1/investigation` | The API root: links to every top-level collection | All |

**Servers, agencies and feeds**

| ID | Endpoint | Returns | Use cases |
|---|---|---|---|
| E02 | `GET /v1/servers` | Monitored OBA servers; filter `base_url` resolves a server's ID | UC-11, UC-14 |
| E03 | `GET /v1/servers/{server_id}` | One server | UC-11 |
| E04 | `GET /v1/servers/{server_id}/agencies` | Agencies seen on a server; filter `external_agency_id` resolves an agency's ID | UC-10 |
| E05 | `GET /v1/agencies/{agency_id}` | One agency | UC-10 |
| E06 | `GET /v1/servers/{server_id}/vehicle-position-endpoints` | Vehicle-position feed URLs a server has used | UC-08, UC-11 |
| E07 | `GET /v1/vehicle-position-endpoints/{endpoint_id}` | One feed URL | UC-08, UC-11 |

**Unmatched stops and trips**

| ID | Endpoint | Returns | Use cases |
|---|---|---|---|
| E08 | `GET /v1/reported-stops` | Reported stops, looked up by `agency_id` and `stop_id` | UC-03, UC-13 |
| E09 | `GET /v1/reported-stops/{reported_stop_id}` | One reported stop | UC-03 |
| E10 | `GET /v1/reported-stops/{reported_stop_id}/unmatched-stop-episodes` | Every unmatched episode for that stop | UC-03, UC-13, UC-17 |
| E11 | `GET /v1/reported-trips` | Reported trips, looked up by `agency_id` and `trip_id` | UC-03, UC-13 |
| E12 | `GET /v1/reported-trips/{reported_trip_id}` | One reported trip | UC-03 |
| E13 | `GET /v1/reported-trips/{reported_trip_id}/unmatched-trip-episodes` | Every unmatched episode for that trip | UC-03, UC-13, UC-17 |
| E14 | `GET /v1/unmatched-stop-episodes` | Unmatched-stop episodes, filtered and paginated | UC-02, UC-05, UC-13, UC-14, UC-15, UC-16 |
| E15 | `GET /v1/unmatched-stop-episodes/{episode_id}` | One unmatched-stop episode | UC-02, UC-04 |
| E16 | `GET /v1/unmatched-stop-episodes/{episode_id}/static-contexts` | What Watchdog's static GTFS said about the stop during the episode | UC-02, UC-04, UC-13 |
| E17 | `GET /v1/unmatched-trip-episodes` | Unmatched-trip episodes, filtered and paginated | UC-01, UC-13, UC-14, UC-16 |
| E18 | `GET /v1/unmatched-trip-episodes/{episode_id}` | One unmatched-trip episode | UC-01, UC-04 |
| E19 | `GET /v1/unmatched-trip-episodes/{episode_id}/static-contexts` | What Watchdog's static GTFS said about the trip during the episode | UC-01, UC-04 |
| E20 | `GET /v1/oba-metrics-responses/{response_id}` | An OBA metrics response that opened or closed an episode | UC-02, UC-15, UC-16 |

**Vehicle anomalies**

| ID | Endpoint | Returns | Use cases |
|---|---|---|---|
| E21 | `GET /v1/vehicles` | Vehicles, looked up by `vehicle_id` with `endpoint_id` or `server_id` | UC-06 |
| E22 | `GET /v1/vehicles/{vehicle_entity_id}` | One vehicle | UC-06 |
| E23 | `GET /v1/vehicles/{vehicle_entity_id}/anomaly-episodes` | Every anomaly episode for that vehicle | UC-06, UC-13, UC-17 |
| E24 | `GET /v1/vehicle-anomaly-episodes` | Vehicle anomaly episodes, filtered and paginated | UC-06, UC-07, UC-08, UC-11, UC-14, UC-20 |
| E25 | `GET /v1/vehicle-anomaly-episodes/{episode_id}` | One vehicle anomaly episode | UC-06, UC-12 |
| E26 | `GET /v1/vehicle-anomaly-episodes/{episode_id}/evidence` | Opening, change and resolution evidence for the episode | UC-06, UC-07, UC-12 |
| E27 | `GET /v1/vehicle-position-evidence/{evidence_id}` | One evidence record | UC-07 |
| E28 | `GET /v1/vehicle-position-responses/{response_id}` | One stored vehicle-position response | UC-08, UC-12 |
| E29 | `GET /v1/bounding-box-versions/{bounding_box_version_id}` | The bounding box applied in a check | UC-07, UC-19 |
| E30 | `GET /v1/vehicle-anomaly-types` | Vehicle anomaly types | UC-09 |
| E31 | `GET /v1/vehicle-anomaly-types/{anomaly_code}` | One anomaly type | UC-09 |
| E32 | `GET /v1/vehicle-anomaly-types/{anomaly_code}/rule-versions` | Rule history of one anomaly type | UC-09, UC-14 |
| E33 | `GET /v1/vehicle-anomaly-rule-versions/{rule_version_id}` | One rule version | UC-07, UC-09 |

**Static GTFS**

| ID | Endpoint | Returns | Use cases |
|---|---|---|---|
| E34 | `GET /v1/gtfs-static-versions` | Static GTFS versions Watchdog published | UC-04, UC-13, UC-14, UC-15 |
| E35 | `GET /v1/gtfs-static-versions/{gtfs_static_version_id}` | One static version, with its sources and agencies | UC-04, UC-13, UC-19 |
| E36 | `GET /v1/static-gtfs-sources/{source_id}` | One static GTFS source URL | UC-04 |
| E37 | `GET /v1/static-gtfs-sources/{source_id}/versions` | That source's content fingerprint in each version | UC-04 |

**Summaries and clusters**

| ID | Endpoint | Returns | Use cases |
|---|---|---|---|
| E38 | `GET /v1/unmatched-stop-clusters` | Open unmatched stops at a given time, grouped by station and S2 cell | UC-05, UC-15 |
| E39 | `GET /v1/cluster-schemes` | Stop-clustering rule sets | UC-05 |
| E40 | `GET /v1/cluster-schemes/{scheme_version}` | One clustering rule set | UC-05 |
| E41 | `GET /v1/episode-counts` | Episodes opened, closed and still open per type over a period, optionally grouped by one dimension | UC-01, UC-07, UC-08, UC-09, UC-10, UC-11, UC-14, UC-15, UC-16, UC-17, UC-18, UC-19, UC-20 |

---

## 2. Investigation use cases

### 2.1 Purpose and terms

Watchdog observes OneBusAway (OBA) servers and their GTFS-Realtime feeds every collection interval, 30 seconds by default. Both sources expose only their current state. OBA's `metrics.json` lists the identifiers that are unmatched now, and a vehicle-position feed lists the vehicles it reports now. When a problem is investigated hours or days later, that state has usually changed. The investigation history stored in PostgreSQL, and this API over it, exist to answer questions about that earlier state.

This section defines the use cases the API must support. Each use case states what prompts the investigation, what the observer wants to learn, which questions the stored data can answer, how to answer them through the API, and what the data cannot establish. The questions are listed with stable identifiers (Q01–Q33) in [Section 2.4](#24-question-catalog), and each use case refers to them.

| Term | Meaning |
|---|---|
| **Observer** | A person investigating a data-quality problem after the fact (see actors below). |
| **Episode** | A continuous period during which Watchdog observed a condition: an identifier reported as unmatched by OBA, or a vehicle anomaly. An episode opens on the first observation of the condition and closes on the first later successful observation without it. |
| **Evidence** | The values Watchdog recorded from a vehicle-position response when a vehicle anomaly opened, changed meaningfully, or closed. |
| **Static context** | What Watchdog's own copy of the static GTFS said about a reported stop or trip. It is not proof of the data OBA used. |
| **Observation time** | The time Watchdog made an observation. Episode boundaries are observation times, not the exact moment a condition began or ended. |

| Actor | Role |
|---|---|
| **Operations operator** | Monitors OBA deployments through OBACloud and responds to alerts. |
| **Agency data maintainer** | Maintains an agency's static GTFS and GTFS-Realtime feeds and fixes the data problems the investigation reveals. |
| **Watchdog maintainer** | Maintains Watchdog's detection rules and verifies their behaviour. |

### 2.2 Use case summary

| ID | Use case | Primary actor | Typical trigger |
|---|---|---|---|
| UC-01 | Identify unmatched trips during a period of degraded trip matching | Operations operator | The trip-match ratio for an agency fell during a past period |
| UC-02 | Reconstruct unmatched stops after an alert has cleared | Operations operator | An unmatched-stop alert fired and later resolved before review |
| UC-03 | Assess the recurrence of an unmatched stop or trip | Agency data maintainer | The same identifier is reported as unmatched repeatedly |
| UC-04 | Determine the static GTFS status of an unmatched identifier | Agency data maintainer | An unmatched stop or trip needs to be checked against static GTFS |
| UC-05 | Locate geographic concentrations of unmatched stops | Agency data maintainer | Unmatched stops appear to concentrate in one area or station |
| UC-06 | Investigate a vehicle shown with an outdated position or not shown | Operations operator | A report that a vehicle disappeared or stopped updating at a known time |
| UC-07 | Investigate implausible vehicle positions | Agency data maintainer | Vehicles reported at invalid coordinates or outside the service area |
| UC-08 | Attribute a feed-wide freshness degradation | Operations operator | Aggregate source-timestamp age rose across a feed |
| UC-09 | Assess the effect of a detection rule change | Watchdog maintainer | A detection threshold or rule changed in a deployment |
| UC-10 | Conduct a periodic data-quality review | Agency data maintainer | A scheduled weekly or monthly review |
| UC-11 | Separate incidents across a feed URL change | Operations operator | A vehicle-position feed URL changed in the configuration |
| UC-12 | Determine how a vehicle anomaly ended | Operations operator | A vehicle anomaly is closed and its outcome must be confirmed |
| UC-13 | Verify the effect of a corrective action | Agency data maintainer | A corrected GTFS or feed fix was published |
| UC-14 | Prepare an incident timeline | Operations operator | A post-incident review requires a factual timeline |
| UC-15 | Explain a spike in unmatched stops | Operations operator | An agency's unmatched-stop count rises sharply |
| UC-16 | Recognise an OBA restart or reload | Operations operator | Many episodes close at the same poll and many reopen minutes later |
| UC-17 | Find identifiers that open and close repeatedly | Agency data maintainer | The same stops, trips or vehicles produce many short episodes |
| UC-18 | Separate a server-wide incident from an agency's data problem | Operations operator | Several agencies on one OBA server degrade at the same time |
| UC-19 | Attribute out-of-bounds vehicles to a bounding box change | Agency data maintainer | A wave of `stopped_out_of_bounds` episodes follows a static GTFS publication |
| UC-20 | Find vehicle anomalies that have no agency | Operations operator | Anomalies appear in server-wide counts but in no agency's view |
| UC-21 | Tell an absence of episodes from an absence of recording | Operations operator | The API shows no episodes for a period when problems were expected |

### 2.3 Use cases

#### UC-01: Identify unmatched trips during a period of degraded trip matching

- **Trigger:** Prometheus shows that an agency's trip-match ratio fell during a past period. The current `metrics.json` no longer lists the affected trip IDs.
- **Objective:** Identify which trip IDs OBA reported as unmatched during that period, and gather the static context needed to direct a fix.
- **Questions answered:** Q01, Q02, Q03, Q07, Q09.
- **Procedure:**
  1. `GET /v1/unmatched-trip-episodes` with `agency_id`, `active_from` and `active_to` set to the degraded period.
  2. For each episode, read `opened_at`, `last_reported_at`, `closed_at` and `duration_seconds`. For an episode that is still open, `last_reported_at` can be up to 10 minutes behind (D31).
  3. Follow `links.static_contexts` to see whether each trip was found in Watchdog's static GTFS and, if so, its route, service and block.
  4. Use `static_found=false` to separate trips absent from static GTFS from trips that exist but were still unmatched.
- **Value to the observer:** Turns a drop in an aggregate ratio into a specific, time-bounded list of trip IDs, already split by likely cause: missing from static GTFS, or present but unmatched.
- **Limitations:** The API reports OBA's classification and Watchdog's static context. It does not state why OBA could not match a trip.

#### UC-02: Reconstruct unmatched stops after an alert has cleared

- **Trigger:** An unmatched-stop alert fired outside working hours and cleared before anyone reviewed it.
- **Objective:** Establish which stops were unmatched, for how long, and how each episode ended.
- **Questions answered:** Q01, Q02, Q03, Q06, Q08.
- **Procedure:**
  1. `GET /v1/unmatched-stop-episodes` with `server_id` or `agency_id` and a window covering the alert.
  2. Read each episode's boundaries and `close_reason`.
  3. Follow `links.static_contexts` for the stop name and location.
  4. Follow `links.opening_response` and `links.closing_response` for the agency's unmatched and matched counts in the responses that opened and closed the episode.
- **Value to the observer:** Preserves the evidence of a transient condition that is no longer visible upstream, so the alert can be reviewed rather than dismissed.
- **Limitations:** `close_reason: "not_reported"` means OBA stopped listing the stop. It does not confirm that the stop became matched. `close_reason: "agency_unlisted"` or `"agency_removed"` means Watchdog closed the episode because the agency disappeared (from OBA's `agencyIDs` or from the configuration); `closed_at` is then the agency's last complete observation: the newest complete response on record, or a later poll that still reported the identifier, which Watchdog records when it closes the episode. It is not when Watchdog recorded the closure. A response recorded this way preserves the observation time and marks the agency's row complete, but counts, `upstream_current_time` and `api_version` are NULL because the poll's values were not saved. It is not an additional poll of OBA, but it does appear in response listings and response counts, so consumers must treat its NULL counts as "not recorded", not as zero.

#### UC-03: Assess the recurrence of an unmatched stop or trip

- **Trigger:** The same stop or trip identifier is observed as unmatched on several occasions.
- **Objective:** Determine whether the condition is persistent, intermittent, or recurring at regular times.
- **Questions answered:** Q04, Q02, Q03, Q05.
- **Procedure:**
  1. `GET /v1/reported-stops?agency_id=&stop_id=` (or `/v1/reported-trips?agency_id=&trip_id=`) to resolve the identifier.
  2. Follow `links` to its episodes collection, which lists every retained episode for that identifier.
  3. Compare the episodes' start times and durations.
- **Value to the observer:** Distinguishes a one-off event from a structural problem. A pattern such as an episode at the same hour every day points to a schedule- or feed-generation cause rather than a data error.
- **Limitations:** History is limited to the retention period (90 days for closed episodes).

#### UC-04: Determine the static GTFS status of an unmatched identifier

- **Trigger:** An agency data maintainer needs to know whether an unmatched stop or trip exists in static GTFS, and whether a static update changed it.
- **Objective:** Establish what Watchdog's static GTFS said about the identifier throughout the episode.
- **Questions answered:** Q07, Q08, Q09, Q10, Q11, Q12.
- **Procedure:**
  1. `GET /v1/unmatched-stop-episodes/{id}/static-contexts` (or the trip equivalent).
  2. Each item states whether the identifier was found, its static attributes, and the period it applies to (`applies_from`, `applies_until`).
  3. Follow `links.gtfs_static_version` to see when that version was published and which source files it contained.
  4. `GET /v1/static-gtfs-sources/{id}/versions` shows whether a source's content changed between versions.
- **Value to the observer:** Separates two cases with different remedies: an identifier missing from static GTFS (correct the static data) and an identifier present but still unmatched (investigate the realtime data or OBA's processing). It also shows whether OBA continued to report an identifier after Watchdog's static GTFS already contained it, which suggests OBA had not yet loaded the newer data.
- **Limitations:** Static context reflects Watchdog's copy of the data. OBA does not report which static GTFS it loaded, so the two cannot be proven identical.

#### UC-05: Locate geographic concentrations of unmatched stops

- **Trigger:** Unmatched stops appear to concentrate around a station or area, often after a static GTFS update.
- **Objective:** Identify the stations and areas with the most unmatched stops at a given time.
- **Questions answered:** Q13, Q14, Q08.
- **Procedure:**
  1. `GET /v1/unmatched-stop-clusters?server_id=&at=` for the time of interest.
  2. Each item gives the S2 cell, the root station when known, and the number of open episodes, with links to those episodes.
  3. `GET /v1/cluster-schemes/{scheme_version}` documents the grouping rules used.
- **Value to the observer:** Directs attention to the station or area where a single correction may resolve many reports.
- **Limitations:** Grouping depends on the stop's static coordinates and parent station. Stops without static context are grouped as `unassigned`.

#### UC-06: Investigate a vehicle shown with an outdated position or not shown

- **Trigger:** A report states that a vehicle disappeared from, or stopped updating in, rider-facing applications at a known time.
- **Objective:** Establish what the vehicle-position feed reported for that vehicle around that time and whether the vehicle's trip was scheduled to be in service.
- **Questions answered:** Q15, Q16, Q17, Q18, Q22, Q23.
- **Procedure:**
  1. `GET /v1/vehicles?server_id=&vehicle_id=` to resolve the vehicle.
  2. Follow `links` to its anomaly episodes, filtered by `anomaly_type=stale_source_timestamp` and a window around the reported time.
  3. Follow `links.evidence` to read the source timestamp the feed carried, Watchdog's observation time, the trip descriptor, and `expected_schedule_state` with its scheduled window.
  4. Read `close_reason` to see whether the episode ended with fresh data, because the vehicle left a complete feed, or because the server or feed was removed from the configuration.
- **Value to the observer:** Distinguishes three cases:
  - the feed carried outdated positions during scheduled service (a feed or device problem);
  - the vehicle's trip had already ended and the feed kept a residual entry (expected behaviour);
  - the vehicle never showed an anomaly (look elsewhere, for example the rider-facing application).
- **Limitations:** The data does not establish the physical state of the vehicle or its equipment. It records only what the feed reported.

#### UC-07: Investigate implausible vehicle positions

- **Trigger:** Vehicles are displayed at invalid coordinates or outside the agency's service area.
- **Objective:** Identify the affected vehicles, the exact values received, and the validation rule or boundary that flagged them.
- **Questions answered:** Q15, Q18, Q19, Q20, Q21.
- **Procedure:**
  1. `GET /v1/vehicle-anomaly-episodes` with `anomaly_type=invalid_coordinate` or `anomaly_type=stopped_out_of_bounds` and a window.
  2. Follow `links.evidence` for the raw coordinates and `position_validation_reason`.
  3. For out-of-bounds episodes, follow `links.bounding_box_version` on the evidence for the four limits actually applied.
- **Value to the observer:** Provides the exact values to give to the feed producer, and confirms whether the boundary was correct. An unexpectedly small box points to a static GTFS problem rather than a realtime one.
- **Limitations:** Raw values are stored as received. The data does not identify the device or process that produced them.

#### UC-08: Attribute a feed-wide freshness degradation

- **Trigger:** Aggregate source-timestamp age metrics show a rise across a feed.
- **Objective:** Identify which vehicles were affected and which feed URL served them.
- **Questions answered:** Q15, Q17, Q24, Q25.
- **Procedure:**
  1. `GET /v1/vehicle-anomaly-episodes?anomaly_type=stale_source_timestamp&endpoint_id=` for the period, or `status=open` during the incident.
  2. Follow `links.endpoint` to confirm the feed URL.
  3. Follow `links.opening_response` to check whether the feed was a full snapshot or a differential update.
- **Value to the observer:** Determines whether a degradation affects a few vehicles (device-level) or most of the fleet (feed-level), which decides who should be contacted.
- **Limitations:** Aggregate trends remain in Prometheus. The API provides the entity-level detail behind them.

#### UC-09: Assess the effect of a detection rule change

- **Trigger:** A detection threshold or rule changed in a deployment, and episode volumes changed.
- **Objective:** Determine which rule version produced each episode and when each version took effect.
- **Questions answered:** Q21, Q26.
- **Procedure:**
  1. `GET /v1/vehicle-anomaly-types/{anomaly_code}/rule-versions` for the version history.
  2. Each episode links to the `rule_version` it was evaluated under.
  3. Compare `GET /v1/episode-counts` for periods before and after the change.
- **Value to the observer:** Separates a real change in data quality from a change in detection rules.
- **Limitations:** Episodes are never re-evaluated under a newer rule.

#### UC-10: Conduct a periodic data-quality review

- **Trigger:** A scheduled weekly or monthly review of an agency's data quality.
- **Objective:** Summarize how many episodes of each type opened, how they closed, and how many remain open.
- **Questions answered:** Q26, Q05, Q24.
- **Procedure:**
  1. `GET /v1/episode-counts?agency_id=&from=&to=` for the review period.
  2. Drill into any type of interest through the matching episode collection.
- **Value to the observer:** Provides a consistent, comparable summary for trend review, with direct links to the underlying detail.
- **Limitations:** Counts cover only the retention period and the anomaly types currently detected.

#### UC-11: Separate incidents across a feed URL change

- **Trigger:** A vehicle-position feed URL changed in the configuration.
- **Objective:** Attribute each incident to the URL that actually supplied it.
- **Questions answered:** Q17, Q15.
- **Procedure:**
  1. `GET /v1/servers/{id}/vehicle-position-endpoints` lists every URL the server has used, including ones no longer configured.
  2. Filter `GET /v1/vehicle-anomaly-episodes` by each `endpoint_id`.
- **Value to the observer:** Prevents incidents from an old feed being attributed to its replacement, which matters when a provider migration is being evaluated.
- **Limitations:** A changed URL is treated as a different endpoint. Watchdog does not record that two URLs served the same logical feed.

#### UC-12: Determine how a vehicle anomaly ended

- **Trigger:** A vehicle anomaly episode is closed, and the observer must establish whether the vehicle recovered.
- **Objective:** Determine the closing condition and the values observed at closure.
- **Questions answered:** Q16, Q18, Q25.
- **Procedure:**
  1. `GET /v1/vehicle-anomaly-episodes/{id}` and read `close_reason`.
  2. Follow `links.evidence` for the `resolution` evidence.
- **Value to the observer:** Distinguishes recovery (`fresh_source_timestamp`, `coordinates_valid_again`, `inside_bounding_box`) from removal (`not_present_in_full_dataset`, which may simply mean the vehicle's trip ended) or removal by configuration (`feed_removed`, which means Watchdog closed the episode because the server or feed was removed from the configuration).
- **Limitations:** Close reasons describe the observed condition, not a physical cause.

#### UC-13: Verify the effect of a corrective action

- **Trigger:** An agency published a corrected static GTFS or fixed a realtime feed.
- **Objective:** Confirm that the related reports stopped after the correction and have not recurred.
- **Questions answered:** Q05, Q02, Q10, Q04, Q23.
- **Procedure:**
  1. `GET /v1/unmatched-stop-episodes?status=open` (or the trip or vehicle equivalent) to confirm no related episodes remain open.
  2. For episodes that closed after the correction, compare `closed_at` with the `published_at` of the new static version linked from their static contexts.
  3. Check the identifier's episode history (UC-03) over the following days for recurrence.
- **Value to the observer:** Gives an evidence-based confirmation that a fix was effective, instead of relying on the absence of new alerts.
- **Limitations:** An episode closing shortly after a correction is consistent with the correction working, but the data alone does not prove causation.

#### UC-14: Prepare an incident timeline

- **Trigger:** A post-incident review requires a factual sequence of events.
- **Objective:** Assemble a timeline of the episodes, static GTFS publications and rule changes during the incident.
- **Questions answered:** Q01, Q02, Q11, Q15, Q16, Q21, Q26.
- **Procedure:**
  1. List the relevant episode collections for the incident window.
  2. `GET /v1/gtfs-static-versions?server_id=&published_from=&published_to=` for static publications in the same window.
  3. Include rule versions whose `effective_at` falls in the window.
  4. Use `GET /v1/episode-counts` for the summary figures.
- **Value to the observer:** Produces a timeline built from recorded observations, suitable for an incident report.
- **Limitations:** All times are Watchdog observation times. The timeline shows when Watchdog observed changes, not when they occurred upstream.

#### UC-15: Explain a spike in unmatched stops

- **Trigger:** An alert or Prometheus shows an agency's unmatched-stop count rising from tens to hundreds.
- **Objective:** Explain the rise: whether a static GTFS change, one area, one poll, or a set of chronic stops accounts for it.
- **Questions answered:** Q01, Q05, Q07, Q11, Q13, Q27, Q28, Q29.
- **Procedure:**
  1. `GET /v1/episode-counts` with `agency_id`, the window and `episode_type=unmatched_stop` for the size of the rise. Add `group_by=static_found` to split stops missing from static GTFS from stops present but still unmatched.
  2. `GET /v1/gtfs-static-versions?server_id=&published_from=&published_to=` for a static publication just before the rise.
  3. `GET /v1/unmatched-stop-clusters?server_id=&at=` for concentration, then a cluster's `links.episodes`.
  4. The same counts with `group_by=opening_response` to see whether most episodes opened at the same poll, and with `group_by=recurrence` to separate stops with earlier episodes from stops reported for the first time in retained history.
  5. Follow a group's `links.episodes` with `include=static_contexts,opening_response` for the details.
- **Value to the observer:** Turns one large number into a few explanations, each with the episodes behind it.
- **Limitations:** Static context is Watchdog's copy, not proof of what OBA used. `no_previous_episode` means none in retained history.

#### UC-16: Recognise an OBA restart or reload

- **Trigger:** Many unmatched episodes close at once, and many of the same identifiers are reported again shortly after.
- **Objective:** Determine whether the closures reflect an OBA restart or reload rather than corrected data.
- **Questions answered:** Q02, Q06, Q27, Q28, Q29.
- **Procedure:**
  1. `GET /v1/episode-counts` with `episode_type` and `group_by=closing_response` for the window. A single poll that closed a large share of episodes stands out.
  2. That group's `links.episodes` lists the episodes it closed.
  3. For episodes that opened soon after, compare `previous_closed_at` with `opened_at`. A gap of minutes means the identifier was reported again.
  4. `GET /v1/oba-metrics-responses/{response_id}` for the counts OBA reported at that poll.
- **Value to the observer:** Prevents a reload from being read as a fix, and identifies when it happened.
- **Limitations:** A metrics response is stored only when it opens or closes an episode. OBA's state between those polls is in Prometheus.

#### UC-17: Find identifiers that open and close repeatedly

- **Trigger:** The same stops, trips or vehicles produce many short episodes.
- **Objective:** Rank identifiers by how often they were reported, and measure the gaps between their episodes.
- **Questions answered:** Q04, Q23, Q29, Q30.
- **Procedure:**
  1. `GET /v1/episode-counts` with `episode_type` and `group_by=entity` for the identifiers with the most episodes in the period.
  2. Follow a group's links to the identifier's episode history and read `previous_closed_at` on each episode for the gaps.
- **Value to the observer:** Separates a few unstable identifiers from a broad problem, and gives the data maintainer a short list to fix.
- **Limitations:** Episode boundaries are observation times, so a gap shorter than the collection interval is not visible.

#### UC-18: Separate a server-wide incident from an agency's data problem

- **Trigger:** Several agencies on one OBA server degrade at the same time.
- **Objective:** Decide whether the cause lies with the OBA server or with each agency's data.
- **Questions answered:** Q27, Q28.
- **Procedure:**
  1. `GET /v1/episode-counts?server_id=&group_by=agency` with `episode_type` for the agencies affected and how badly.
  2. The same with `group_by=opening_response`. One OBA metrics response covers every agency on the server, so episodes of several agencies opening at the same poll point to the server.
- **Value to the observer:** Directs the operator to the OBA deployment instead of to each agency.
- **Limitations:** Grouping shows that episodes opened together, not why.

#### UC-19: Attribute out-of-bounds vehicles to a bounding box change

- **Trigger:** A wave of `stopped_out_of_bounds` episodes follows a static GTFS publication.
- **Objective:** Confirm whether a changed bounding box produced the wave.
- **Questions answered:** Q11, Q20, Q27.
- **Procedure:**
  1. `GET /v1/episode-counts?episode_type=stopped_out_of_bounds&group_by=bounding_box_version` for the window.
  2. `GET /v1/bounding-box-versions/{bounding_box_version_id}` for the old and new limits.
  3. `GET /v1/gtfs-static-versions/{gtfs_static_version_id}` for the static version that produced the new box.
- **Value to the observer:** Shows whether the vehicles moved or the boundary did, which decides whether the static data or the feed needs correcting.
- **Limitations:** Bounding boxes are derived from Watchdog's static GTFS.

#### UC-20: Find vehicle anomalies that have no agency

- **Trigger:** Anomalies appear in server-wide counts but in no agency's view.
- **Objective:** Find anomalies whose vehicle could not be attributed to an agency, and why.
- **Questions answered:** Q31.
- **Procedure:**
  1. `GET /v1/episode-counts?server_id=&group_by=attribution_reason` with `episode_type`.
  2. `GET /v1/vehicle-anomaly-episodes?server_id=&agency_id=none` for those episodes, optionally filtered by `attribution_reason`.
- **Value to the observer:** Prevents anomalies from being missed because attribution failed, and names the attribution problem to fix, such as `unknown_route_id`.
- **Limitations:** Attribution uses Watchdog's static GTFS route and trip index at the time of the observation.

#### UC-21: Tell an absence of episodes from an absence of recording

- **Trigger:** The API shows no episodes for a period when problems were expected.
- **Objective:** Establish whether nothing was observed or Watchdog failed to record it.
- **Questions answered:** None through the API.
- **Procedure:** Check Watchdog's Prometheus metrics: `watchdog_investigation_history_write_failures_total` for failed history writes (D30), and the collection metrics for whether the server was being polled.
- **Value to the observer:** Prevents a gap in recording from being read as a period without problems.
- **Limitations:** The investigation store does not record its own availability (ADR 0001).

### 2.4 Question catalog

Each question below can be answered from the stored data. The use cases above refer to these identifiers.

**Unmatched stops and trips**

| ID | Question | Resource |
|---|---|---|
| Q01 | Which stop or trip IDs did OBA report as unmatched for a server or agency during a time range? | `GET /v1/unmatched-stop-episodes`, `GET /v1/unmatched-trip-episodes` with `agency_id`, `active_from`, `active_to` |
| Q02 | When was each identifier first reported, last reported, and no longer reported? | Episode document: `opened_at`, `last_reported_at`, `closed_at` |
| Q03 | How long did each unmatched period last? | Episode document: `duration_seconds` |
| Q04 | How often has the same identifier become unmatched again? | `GET /v1/reported-stops/{id}/unmatched-stop-episodes`, `GET /v1/reported-trips/{id}/unmatched-trip-episodes` |
| Q05 | Which identifiers are unmatched now? | Episode collections with `status=open` |
| Q06 | What unmatched and matched counts did the responses that opened or closed an episode contain? | `GET /v1/oba-metrics-responses/{id}` |

**Static GTFS context**

| ID | Question | Resource |
|---|---|---|
| Q07 | Was the identifier present in Watchdog's static GTFS? | `…/static-contexts` (`static_stop_found`, `static_trip_found`); filter `static_found` |
| Q08 | What were the stop's name, coordinates, parent station and location type? | `GET /v1/unmatched-stop-episodes/{id}/static-contexts` |
| Q09 | What route, service and block did an unmatched trip belong to? | `GET /v1/unmatched-trip-episodes/{id}/static-contexts` |
| Q10 | Did the static context change while the episode was open, and when? | `…/static-contexts` (items with `applies_from` and `applies_until`) |
| Q11 | Which static GTFS version was loaded, when was it published, and which sources did it contain? | `GET /v1/gtfs-static-versions/{id}` |
| Q12 | Did a static source's content change between versions? | `GET /v1/static-gtfs-sources/{id}/versions` |
| Q13 | Where were unmatched stops concentrated at a given time? | `GET /v1/unmatched-stop-clusters` |
| Q14 | Which clustering rules produced that grouping? | `GET /v1/cluster-schemes/{scheme_version}` |

**Vehicle anomalies**

| ID | Question | Resource |
|---|---|---|
| Q15 | Which vehicles had anomalies of a given type during a time range? | `GET /v1/vehicle-anomaly-episodes` with `anomaly_type` and a window |
| Q16 | When did each anomaly begin and end, and what condition closed it? | Vehicle anomaly episode document |
| Q17 | Which vehicle-position feed URL reported it? | `GET /v1/vehicle-position-endpoints/{id}` |
| Q18 | What did the vehicle report when the anomaly opened, changed and closed? | `GET /v1/vehicle-anomaly-episodes/{id}/evidence` |
| Q19 | Why were the coordinates considered invalid? | Evidence `position_validation_reason` |
| Q20 | Which bounding box was applied? | `GET /v1/bounding-box-versions/{id}` |
| Q21 | Which rule and threshold flagged the anomaly, and since when was that rule in effect? | `GET /v1/vehicle-anomaly-rule-versions/{id}` |
| Q22 | Was the vehicle's trip scheduled to be in service, and in what window? | Evidence `expected_schedule_state`, `expected_schedule_reason`, `expected_window_start`, `expected_window_end` |
| Q23 | Has the same vehicle had the same anomaly again? | `GET /v1/vehicles/{id}/anomaly-episodes` |
| Q24 | Which vehicles have an anomaly open now? | `GET /v1/vehicle-anomaly-episodes?status=open` |
| Q25 | Was the feed response a full snapshot or a differential update? | `GET /v1/vehicle-position-responses/{id}` (`incrementality`) |

**Summaries**

| ID | Question | Resource |
|---|---|---|
| Q26 | How many episodes of each type opened, closed (by reason) and remain open over a period? | `GET /v1/episode-counts` |

**Breakdowns and recurrence**

| ID | Question | Resource |
|---|---|---|
| Q27 | How is a set of episodes split by agency, static presence, poll, cluster, route, version, rule, reason or recurrence? | `GET /v1/episode-counts` with `episode_type` and `group_by` |
| Q28 | Which episodes opened or closed at the same poll? | `group_by=opening_response` or `closing_response`, then the group's `links.episodes` |
| Q29 | Has this identifier had an episode before, and when did the previous one close? | Episode document: `previous_episode_count`, `previous_closed_at` |
| Q30 | Which identifiers had the most episodes in a period? | `group_by=entity` |
| Q31 | Which vehicle anomalies have no agency, and why? | `group_by=attribution_reason`; `GET /v1/vehicle-anomaly-episodes?agency_id=none` |
| Q32 | Which unmatched stops in one cluster were open at a given time? | `GET /v1/unmatched-stop-episodes` with `open_at` and the cluster filters |
| Q33 | When did a wave of episodes start and peak? | `group_by=opened_hour` or `opened_day` |

Q06 is limited by design. Watchdog stores an OBA metrics response only when it opens or closes an episode, not on every poll. Continuous count history remains in Prometheus.

### 2.5 Limits of the evidence

The following cannot be established from the stored data. The API must not present information that implies otherwise.

| Not established | Reason |
|---|---|
| That an identifier became matched or was fixed | OBA lists unmatched identifiers but reports only counts of matched ones. An episode closes as `not_reported`. |
| Why OBA classified an identifier as unmatched | Only what OBA reported is stored; Watchdog does not infer a cause. |
| Which static GTFS OBA used | OBA does not report its static GTFS version. Static context is Watchdog's copy. |
| What happened between observations | Episode boundaries are observation times. |
| The physical cause of a vehicle anomaly | Evidence records feed values, not vehicle or equipment state. |
| A vehicle's complete path or position history | Only anomaly evidence is stored, not every position. |
| When a vehicle left a feed Watchdog still fetched, or when PostgreSQL was unavailable | A vehicle absent from a full response is now established as an episode close (`not_present_in_full_dataset`); when the server or feed itself left the configuration the episode closes as `feed_removed`. PostgreSQL availability recording remains deferred in ADR 0001. |
| Anything before the investigation store was deployed | Earlier Prometheus history is not imported. |
| How many vehicles a feed carried | Only anomaly evidence is stored. Fleet size is in Prometheus. |
| OBA's counts between stored polls | A metrics response is stored only when it opens or closes an episode. |
| Whether a stored response was a poll of OBA | An episode closed because its agency disappeared may close against a response recorded at closure that preserves only the observation time and the agency row's completeness (counts, `upstream_current_time` and `api_version` NULL). Such a row is a saved observation, not an additional poll, and it counts in response listings and counts. |
| Whether Watchdog was recording during a period | Failed history writes are lost (D18). They are counted in Prometheus (D30), not stored. |
| Whether an identifier was reported before retained history | `previous_episode_count` counts retained episodes only (D28). |


---

## 3. Conventions

### Resources and URIs

- All resources live under the existing `/v1/` prefix, alongside `GET /v1/healthcheck` (`internal/app/routes.go`).
- **Collections** are plural nouns (`/v1/vehicles`); **documents** are a collection plus an ID (`/v1/vehicles/{id}`). Sub-collections express ownership (`/v1/vehicles/{id}/anomaly-episodes`). The API has no stores or controllers.
- Path segments are lowercase and hyphenated. There are no trailing slashes, verbs, or file extensions such as `.json`.
- **IDs in paths are internal database IDs** (`vehicle_entity_id`, `unmatched_stop_episode_id`, …). Clients treat URIs as opaque and follow `links` rather than building them.
- **External identifiers** (OBA stop and trip IDs, GTFS-Realtime vehicle IDs, agency IDs) are query filters, because they are only unique within a scope: an agency or a feed.
- **Query parameters and JSON fields use `snake_case`**, matching the schema and the existing healthcheck JSON. Times are RFC 3339 in UTC, for example `2026-10-24T14:05:30Z`.

### Methods

- The API is read-only. Every route supports `GET` and `HEAD`; Watchdog alone writes the data.
- `httprouter` does not add `HEAD` automatically, so each route is registered for both methods. Go's `net/http` drops the body for `HEAD`.
- `OPTIONS` is answered by `httprouter`'s default handling, with an `Allow: GET, HEAD, OPTIONS` header.
- Any other method returns `405 Method Not Allowed` with the same `Allow` header (also `httprouter`'s default).

### Authentication

- Clients send `Authorization: Bearer <token>`. Watchdog compares the token in constant time with `INVESTIGATION_API_TOKEN` and, when set, `INVESTIGATION_API_TOKEN_NEXT`. Accepting two tokens lets a token be rotated without downtime (D8).
- When `INVESTIGATION_API_TOKEN` is unset, the investigation routes are not registered, so they return `404`. An open-source deployment exposes no entity history by accident.
- There is one shared token. OBACloud is the trusted client: it authenticates its own users and checks their server and agency permissions before it calls Watchdog. Watchdog does not know about users, so it never returns `403`.
- The token is never logged.

### Status codes

| Code | When |
|---|---|
| `200 OK` | Success. |
| `304 Not Modified` | `If-None-Match` matches the current `ETag`. |
| `400 Bad Request` | Invalid or unknown query parameter, an invalid cursor, a filter combination the API requires (see Query limits), or a time window over the limit. |
| `401 Unauthorized` | Missing or wrong bearer token. The response includes `WWW-Authenticate: Bearer realm="watchdog-investigation"`. |
| `404 Not Found` | No resource for that URI, including an ID whose episode has expired under the 90-day retention. |
| `405 Method Not Allowed` | Any method other than `GET`, `HEAD`, `OPTIONS`. Includes `Allow`. |
| `406 Not Acceptable` | The most specific `Accept` media range matching `application/json` (`application/json`, `application/*`, or `*/*`) has `q=0`, or no range matches (equally specific ranges resolve to the highest `q`). |
| `500 Internal Server Error` | Unexpected failure; reported to Sentry. |
| `503 Service Unavailable` | The investigation database is disabled or was unavailable at startup (`Application.InvestigationDB` is nil), or the request's queries exceeded the 5-second timeout (D4). |

### Media types and errors

- Successful responses are `Content-Type: application/json`.
- Errors use `application/problem+json` (RFC 9457) with `type`, `title`, `status`, `detail`, and, for `400`, `invalid_params`:

```json
{
  "type": "https://github.com/OneBusAway/watchdog/blob/main/docs/investigation-api.md#query-limits",
  "title": "Invalid query parameters",
  "status": 400,
  "detail": "The time window may be at most 31 days.",
  "invalid_params": [
    { "name": "active_to", "reason": "must be within 31 days of active_from" }
  ]
}
```

### Pagination

- Collections use cursor pagination, with `page_size` (default `50`, maximum `200`) and an opaque `cursor`. Clients must not decode or build cursors; the format is fixed in D6 for implementers only.
- Episode collections are ordered by episode ID descending. Episodes are inserted when they open, so this is newest-opened first, and the order stays stable while new episodes arrive.
- A page has `items` and `links`. `links.next` is present only when another page exists, and clients follow it as is.
- There is no total count, because counting large filtered sets is expensive. `GET /v1/episode-counts` provides totals.

### Query limits

- **Time window:** `active_from`/`active_to` select episodes whose open period overlaps the window. An open episode counts as active until now. The default and maximum below do not apply to E10, E13, E23 and E34, which are scoped to one identity or are small (D19).
  - When `status=open`, the window is optional.
  - Otherwise it defaults to the last 24 hours, and `active_to - active_from` may be at most 31 days.
- **Opened window and instant:** `opened_from`/`opened_to` select episodes that opened in `[opened_from, opened_to)`, at most 31 days apart. `open_at` selects episodes open at that instant. Either one replaces the default 24-hour active window.
- **Scoped filters:**
  - `stop_id` and `trip_id` require `agency_id`.
  - `vehicle_id` requires `endpoint_id` or `server_id`.
- **Clusters:** `/v1/unmatched-stop-clusters` requires `server_id` and `at`.
- **Counts:** `/v1/episode-counts` requires `from` and `to`, at most 31 days apart. `group_by` requires `episode_type` when the dimension applies to only some types, and `group_by=opened_hour` allows at most 7 days (D26).
- **Unattributed vehicles:** `agency_id=none` is accepted only by `/v1/vehicle-anomaly-episodes`.
- **Unknown parameters** are rejected with `400`, so a typo never silently returns an unfiltered list.

### Caching and conditional requests

`middleware.SecurityHeaders` sets `Cache-Control: no-store` on every response before the handler runs. Investigation handlers replace it with the following:

| Representation | `Cache-Control` | Validators |
|---|---|---|
| Closed episodes, their static contexts, and static versions | `private, max-age=86400` (they do not change, except as noted below) | Strong `ETag`; `Last-Modified` (`closed_at` for closed episodes and their static contexts; `published_at` for static versions) |
| Other unchanging records: cluster schemes, evidence, static sources, rule versions, bounding boxes, responses, reported stops/trips, vehicles | `private, max-age=86400` (they do not change, except as noted below) | Strong `ETag` |
| Open episodes, collections, clusters, counts | `private, max-age=<fetch interval>` (30 seconds by default) | Strong `ETag` |
| Any response to a request with `include`, unless every resource the endpoint can include is immutable (see below) | `private, max-age=<fetch interval>` (30 seconds by default) | Strong `ETag` |

- `private` keeps shared caches from storing authenticated data.
- The `ETag` is a hash of the response body, and a matching `If-None-Match` returns `304`.
- A closed episode's `previous_episode_count` drops when retention deletes an earlier episode of the same identity (D28), and its `ETag` changes with it. A day of staleness is acceptable for that count, so closed episodes keep `max-age=86400`.
- A response is only as fresh as its most changeable part. An immutable resource can include resources that change, such as its `server` or `agency`, so a request with `include` gets the short cache, one fetch interval (30 seconds by default), whichever of the endpoint's names it requests. Caching too short costs one extra request when a client asks again; caching too long silently returns outdated data. Because the rule doesn't depend on which names an endpoint can include, it stays correct as new loaders are added.
- An endpoint may keep `max-age=86400` with `include` only when every resource it can include is immutable. Its handler then says so in a comment, so the choice isn't mistaken for a bug or broken by a later include.

### Hypermedia links

Every representation has a `links` object of absolute-path URIs:
- `self` always.
- `next` on paged collections.
- Related resources by name, for example `server`, `agency`, `reported_stop`, `reported_trip`, `opening_response`, `closing_response`, `static_contexts`, `evidence`, `opening_evidence`, `vehicle`, `endpoint`, `rule_version`, `bounding_box_version`, `gtfs_static_version`.

A link is omitted when the target does not exist, such as `closing_response` on an open episode.

### Including related resources

A client often needs a resource together with the resources it links to. For example, investigating an unmatched stop needs the episode, its static contexts, and the responses that opened and closed it. Instead of one request per link, the client can name links in an `include` parameter:

```
GET /v1/unmatched-stop-episodes/4812?include=static_contexts,opening_response,closing_response
```

This is the compound-document pattern, also called sideloading.

Rules:

- **Include names are link names.** Each name in `include` must be a link the resource's representation can carry.
- **Which links can be included follows from the kind of link** (D1):
  - every to-one link, on single resources and on collections, for example `reported_stop`, `agency`, `server`, `opening_response`, `closing_response`, `vehicle`, `endpoint`, `rule_version`, `gtfs_static_version`, `bounding_box_version` and `episode`;
  - the two to-many links bounded by one episode: `static_contexts` and `evidence` (both unpaginated, D22). Other to-many links, such as a server's `agencies`, cannot be included;
  - never `self` or `next`.

  A name that cannot be included on the endpoint, a repeated name, or an empty name returns `400`.
- **One `included` object per response.** Its keys are link URLs. Each value is exactly the representation a `GET` on that URL returns, without that representation's own `included`. A URL appears once, however many items link to it, so a page of episodes opened by one poll embeds that response once. Clients read `included[item.links.<name>]`.
- **Resources never change shape.** A resource's own fields and `links` are the same whatever `include` asks for. Without `include`, there is no `included` key.
- **Depth is one level.** Included resources never contain further included resources.
- **Absent links have no entry.** When a link is absent, for example `closing_response` on an open episode, there is nothing to include for that item.
- **One transaction, a fixed number of queries.** The server reads the resource and every included resource in the same read-only transaction. It never runs one query per item: each include name costs one batched query over the distinct targets (`WHERE id = ANY($1)`).

Keys are URLs rather than a type and ID pair, so clients keep treating URIs as opaque.

Response shape:

```json
{
  "items": [
    {
      "unmatched_stop_episode_id": 4815,
      "status": "open",
      "links": {
        "self": "/v1/unmatched-stop-episodes/4815",
        "opening_response": "/v1/oba-metrics-responses/91873",
        "static_contexts": "/v1/unmatched-stop-episodes/4815/static-contexts"
      }
    },
    {
      "unmatched_stop_episode_id": 4814,
      "status": "open",
      "links": {
        "self": "/v1/unmatched-stop-episodes/4814",
        "opening_response": "/v1/oba-metrics-responses/91873",
        "static_contexts": "/v1/unmatched-stop-episodes/4814/static-contexts"
      }
    }
  ],
  "included": {
    "/v1/oba-metrics-responses/91873": { "response_id": 91873, "observed_at": "2026-10-23T22:41:02Z" },
    "/v1/unmatched-stop-episodes/4815/static-contexts": { "items": [], "links": { "self": "/v1/unmatched-stop-episodes/4815/static-contexts" } },
    "/v1/unmatched-stop-episodes/4814/static-contexts": { "items": [], "links": { "self": "/v1/unmatched-stop-episodes/4814/static-contexts" } }
  },
  "links": { "self": "/v1/unmatched-stop-episodes?agency_id=3&include=opening_response,static_contexts" }
}
```

(Fields are shortened here; each included object is the full representation.)

### Wording rules

These carry over from the ADR and the schema document:
- Every episode has `status`: `open` or `closed`.
- Unmatched episodes expose `close_reason`: `"not_reported"` when a complete response stopped listing the ID, `"agency_unlisted"` or `"agency_removed"` when the agency disappeared. No representation has `resolved`, `fixed`, or `matched` fields.
- Static context is labelled `"source": "watchdog_static_gtfs"`. It is what Watchdog's static GTFS said, not proof of what OBA used.
- `opened_at` and `closed_at` are Watchdog observation times, not the moment a condition actually began or ended.
- Vehicle close reasons describe the observed closing condition, such as `not_present_in_full_dataset`, `feed_removed`, or a recovery value, never a cause.
- Recurrence values are `has_previous_episode` and `no_previous_episode`. They describe retained history only, so no representation uses words such as `new` or `first_time`.

---

## 4. Endpoint reference

This section describes every endpoint listed in [Section 1](#1-supported-endpoints), using the same identifiers. The **Source tables** column names the tables in `internal/db/migrations/00001_create_investigation_schema.sql`. Collection endpoints accept `page_size` and `cursor` in addition to the filters listed. Which links an endpoint can include follows from [Including related resources](#including-related-resources): every to-one link in its representation, plus `static_contexts` or `evidence` where it has them. Episode endpoints read the episode views added in migration `00002` (D29).

### 4.1 Entry point

| ID | Endpoint | Description |
|---|---|---|
| E01 | `/v1/investigation` | API root document. Its `links` name every top-level collection. Clients start here and follow links. |

### 4.2 Servers, agencies and feeds

| ID | Endpoint | Description | Source tables |
|---|---|---|---|
| E02 | `/v1/servers` | Monitored OBA servers, each with `configured` (D12). Optional filter `base_url`: returns the server whose `normalized_base_url` equals the normalized value, or an empty list (D10). | `onebusaway_server` |
| E03 | `/v1/servers/{server_id}` | One server: `normalized_base_url`, `display_name`, `created_at`, `configured` (D12). | `onebusaway_server` |
| E04 | `/v1/servers/{server_id}/agencies` | Agencies seen on the server. Optional filter `external_agency_id`: returns the matching agency or an empty list (D10). | `agency` |
| E05 | `/v1/agencies/{agency_id}` | One agency: `external_agency_id`, `current_name`. | `agency` |
| E06 | `/v1/servers/{server_id}/vehicle-position-endpoints` | Feed sources used by the server, including ones no longer configured, each with `configured` (D12). | `vehicle_position_endpoint` |
| E07 | `/v1/vehicle-position-endpoints/{endpoint_id}` | One feed source, with credentials already removed, and `configured` (D12). | `vehicle_position_endpoint` |

### 4.3 Unmatched stops and trips

| ID | Endpoint | Description | Source tables |
|---|---|---|---|
| E08 | `/v1/reported-stops` | Looks up a reported stop. Requires `agency_id` and `stop_id`. | `reported_stop` |
| E09 | `/v1/reported-stops/{reported_stop_id}` | One reported stop identity. | `reported_stop` |
| E10 | `/v1/reported-stops/{reported_stop_id}/unmatched-stop-episodes` | Every retained episode for the stop: its recurrence history. Accepts `status`, `active_from`, `active_to`. | `unmatched_stop_episode` |
| E11 | `/v1/reported-trips` | Looks up a reported trip. Requires `agency_id` and `trip_id`. | `reported_trip` |
| E12 | `/v1/reported-trips/{reported_trip_id}` | One reported trip identity. | `reported_trip` |
| E13 | `/v1/reported-trips/{reported_trip_id}/unmatched-trip-episodes` | Every retained episode for the trip. Accepts `status`, `active_from`, `active_to`. | `unmatched_trip_episode` |
| E14 | `/v1/unmatched-stop-episodes` | Unmatched-stop episodes. Filters below. | `unmatched_stop_episode_view` (D29) |
| E15 | `/v1/unmatched-stop-episodes/{episode_id}` | One episode: boundaries, `last_reported_at` (up to 10 minutes behind while the episode is open, D31), `close_reason`, `previous_episode_count`, `previous_closed_at` (D28), links. | as E14 |
| E16 | `/v1/unmatched-stop-episodes/{episode_id}/static-contexts` | Static context items in time order: `static_stop_found`, stop name, coordinates, parent station, location type, `applies_from`, `applies_until`. | `unmatched_stop_episode_metadata`, `stop_metadata_version`, `gtfs_static_version` |
| E17 | `/v1/unmatched-trip-episodes` | Unmatched-trip episodes. Filters below. | `unmatched_trip_episode_view` (D29) |
| E18 | `/v1/unmatched-trip-episodes/{episode_id}` | One episode: boundaries, `last_reported_at` (up to 10 minutes behind while the episode is open, D31), `close_reason`, `previous_episode_count`, `previous_closed_at` (D28), links. | as E17 |
| E19 | `/v1/unmatched-trip-episodes/{episode_id}/static-contexts` | Static context items in time order: `static_trip_found`, `route_id`, `service_id`, `block_id`, `applies_from`, `applies_until`. | `unmatched_trip_episode_metadata`, `trip_metadata_version`, `gtfs_static_version` |
| E20 | `/v1/oba-metrics-responses/{response_id}` | A stored OBA metrics response: `observed_at`, `upstream_current_time`, `api_version`, and per-agency rows with `response_complete` and the four counts. A response recorded when an episode closed because its agency disappeared preserves only `observed_at` and the agency row's completeness; counts, upstream current time and API version are NULL (2.5). | `onebusaway_metrics_response(_agency)` |

**Filters for E14 and E17:**
- `server_id`, `agency_id`, `status=open|closed`, `active_from`, `active_to`, `close_reason`.
- `stop_id` (E14) or `trip_id` (E17), which require `agency_id`.
- `static_found=true|false`, matching the episode's latest static context.
- `opened_from`, `opened_to`: episodes that opened in the window. `open_at`: episodes open at that instant.
- `opening_response_id`, `closing_response_id`: episodes opened or closed by that OBA metrics response.
- `gtfs_static_version_id`, matching the episode's latest static context.
- `recurrence=has_previous_episode|no_previous_episode` (D28).
- `route_id` (E17), matching the latest static context.
- `cell_id`, `root_station_id` and `scheme_version` (E14; `scheme_version` defaults to the newest scheme), matching the cluster assignment of the static context that applies at `open_at`, or of the latest static context when `open_at` is absent.

**`applies_from` and `applies_until` (E16, E19)** follow the schema document's ordering rule:
- `applies_from` is the later of the version's `published_at` and the episode's `opened_at`.
- `applies_until` is the next item's `applies_from`. For the last item, it is the episode's `closed_at`, or `null` while the episode is open.

### 4.4 Vehicle anomalies

| ID | Endpoint | Description | Source tables |
|---|---|---|---|
| E21 | `/v1/vehicles` | Looks up a vehicle by its feed vehicle ID. Requires `vehicle_id` and either `endpoint_id` or `server_id`. | `vehicle_entity` |
| E22 | `/v1/vehicles/{vehicle_entity_id}` | One vehicle identity, linked to its endpoint. | `vehicle_entity` |
| E23 | `/v1/vehicles/{vehicle_entity_id}/anomaly-episodes` | Every retained anomaly episode for the vehicle. Accepts `anomaly_type`, `status`, `active_from`, `active_to`. | `vehicle_anomaly_episode` |
| E24 | `/v1/vehicle-anomaly-episodes` | Vehicle anomaly episodes. Filters below. | `vehicle_anomaly_episode_view` (D29) |
| E25 | `/v1/vehicle-anomaly-episodes/{episode_id}` | One episode: type, rule version, `opened_at`, `closed_at`, `close_reason`, `previous_episode_count`, `previous_closed_at` (D28). | as E24 |
| E26 | `/v1/vehicle-anomaly-episodes/{episode_id}/evidence` | Opening, meaningful-change and resolution evidence in time order, each with its `evidence_role`. A `meaningful_change` row exists only where the trip changed (D14). | `vehicle_anomaly_episode_evidence`, `vehicle_position_evidence` |
| E27 | `/v1/vehicle-position-evidence/{evidence_id}` | One evidence record with every stored value, except that `NaN` and `Infinity` are returned as `null`. A `null` speed can therefore also mean the feed sent an invalid value. | `vehicle_position_evidence` |
| E28 | `/v1/vehicle-position-responses/{response_id}` | A stored feed response: `observed_at`, `source_header_time`, `incrementality`, `payload_sha256`. | `vehicle_position_response` |
| E29 | `/v1/bounding-box-versions/{bounding_box_version_id}` | The four limits actually applied, with scope (server-wide or agency) and static version. | `bounding_box_version` |
| E30 | `/v1/vehicle-anomaly-types` | Anomaly types: `stale_source_timestamp`, `invalid_coordinate`, `stopped_out_of_bounds`, `invalid_timestamp`. | `vehicle_anomaly_type` |
| E31 | `/v1/vehicle-anomaly-types/{anomaly_code}` | One type. The path uses the stable code instead of the numeric ID. | `vehicle_anomaly_type` |
| E32 | `/v1/vehicle-anomaly-types/{anomaly_code}/rule-versions` | That type's rule history, newest `effective_at` first. | `vehicle_anomaly_rule_version` |
| E33 | `/v1/vehicle-anomaly-rule-versions/{rule_version_id}` | One rule version: `rule_logic_version`, thresholds, `effective_at`, `watchdog_build_version`. | `vehicle_anomaly_rule_version` |

**Filters for E24:**
- `server_id`, `agency_id`, `endpoint_id`, and `vehicle_id` (which requires `endpoint_id` or `server_id`).
- `anomaly_type` (a code), `status`, `close_reason`, `active_from`, `active_to`.
- `agency_id` matches the agency attributed in the episode's opening evidence. `agency_id=none` selects episodes whose opening evidence has no agency.
- `opened_from`, `opened_to`, `open_at` and `recurrence`, as for E14 and E17.
- `opening_response_id`, `closing_response_id`: episodes opened or closed by that vehicle-position response.
- `rule_version_id`, matching the episode.
- `route_id`, `gtfs_static_version_id`, `bounding_box_version_id`, `position_validation_reason`, `attribution_reason` and `expected_schedule_state`, matching the opening evidence.

### 4.5 Static GTFS

| ID | Endpoint | Description | Source tables |
|---|---|---|---|
| E34 | `/v1/gtfs-static-versions` | Static versions Watchdog published, newest first. Accepts `server_id`, `published_from`, `published_to`. | `gtfs_static_version` |
| E35 | `/v1/gtfs-static-versions/{gtfs_static_version_id}` | One version: `published_at`, `combined_content_sha256`, `parser_version`, its sources with `source_content_sha256`, and the agencies it covers. | `gtfs_static_version(_source/_agency)`, `static_gtfs_source` |
| E36 | `/v1/static-gtfs-sources/{source_id}` | One static source URL. | `static_gtfs_source` |
| E37 | `/v1/static-gtfs-sources/{source_id}/versions` | The versions that included this source, with that source's hash in each, newest first. A hash that differs from the next item's shows the content changed. | `gtfs_static_version_source` |

### 4.6 Summaries and clusters

These endpoints are computed from stored rows on request. They are read-only queries, not controllers, because they have no side effects.

| ID | Endpoint | Description | Computation |
|---|---|---|---|
| E38 | `/v1/unmatched-stop-clusters` | Requires `server_id` and `at`; accepts `agency_id` and `scheme_version` (default: the newest scheme). Returns unmatched stops open at `at`, grouped by root station and S2 cell. Each item has the cell (`cell_id`, level, centre), the root station (name and ID when known), `open_episode_count`, and `links.episodes`: `/v1/unmatched-stop-episodes` filtered by `server_id`, `open_at`, `scheme_version`, `cell_id` and, when known, `root_station_id`. Stops with no static context or assignment are grouped under `unassigned`, which has no `links.episodes`. | Open episodes at `at` → the static context applying at `at` → `stop_cluster_assignment` for the scheme → `s2_cell` |
| E39 | `/v1/cluster-schemes` | Clustering rule sets. | `cluster_scheme` |
| E40 | `/v1/cluster-schemes/{scheme_version}` | One rule set: S2 level, station grouping, description. | `cluster_scheme` |
| E41 | `/v1/episode-counts` | Requires `from` and `to`; accepts `server_id` and `agency_id`. For `[from, to)`, returns per episode type (`unmatched_stop`, `unmatched_trip`, and each vehicle anomaly code) the number `opened`, `closed` by `close_reason`, and `open_at_to`. Accepts `episode_type` and `group_by` (see Grouped counts below, D26). The response always includes `episode_type` and `group_by` (null when unspecified), and `groups_truncated` (false when no groups were truncated or when the response is ungrouped). | Counts over the episode views (D29) |

**Grouped counts (E41).** With `group_by`, each item is one group of one episode type. It has a `value`, the same counts as an ungrouped item, and `links`. A group whose value is a resource links to it under the dimension's name (for example `links.agency`), so it can be included. Each group has `links.episodes`: the episode list filtered to the group's episodes, with `opened_from`/`opened_to` set to `from`/`to` (D27). A `null` group has `links.episodes` only when a filter can select it: `agency_id=none` for unattributed vehicles, and `status=open` for the `null` group of `closing_response`.

| `group_by` | Episode types | Value comes from |
|---|---|---|
| `agency` | all | The episode's agency. For vehicle episodes, the opening evidence's agency, with a `null` group for unattributed vehicles |
| `endpoint` | vehicle | The vehicle's feed URL |
| `opening_response` | all | The poll that opened the episode. For unmatched episodes this is the server-wide `response_id`, not the per-agency row |
| `closing_response` | all | The poll that closed it |
| `static_found` | unmatched | The episode's latest static context |
| `gtfs_static_version` | all | Unmatched: the latest static context. Vehicle: the opening evidence |
| `route_id` | `unmatched_trip`, vehicle | Trip: the latest static context. Vehicle: the opening evidence |
| `cluster` | `unmatched_stop` | The latest static context's cluster assignment under `scheme_version` (default: the newest scheme) |
| `rule_version` | vehicle | The episode's rule version |
| `bounding_box_version` | `stopped_out_of_bounds` | The opening evidence |
| `position_validation_reason` | `invalid_coordinate` | The opening evidence |
| `attribution_reason` | vehicle | The opening evidence |
| `expected_schedule_state` | vehicle | The opening evidence |
| `recurrence` | all | `has_previous_episode` or `no_previous_episode` (D28) |
| `entity` | all | The stop, trip or vehicle |
| `opened_hour`, `opened_day` | all | The UTC hour or day the episode opened |

"vehicle" means the four vehicle anomaly codes. A grouped response has at most 200 groups, ordered by `opened` descending, or by time for `opened_hour` and `opened_day`. A response with more groups has `groups_truncated: true`.

---

## 5. Example representations

Fields marked † are **derived** by the API rather than stored as a column:
- `status`: open or closed, from whether a closing response exists.
- `opened_at` / `closed_at`: the opening and closing responses' `observed_at`.
- `duration_seconds`: `closed_at - opened_at`.
- `applies_from` / `applies_until`: see [Section 4.3](#43-unmatched-stops-and-trips).
- `source`: a constant.
- `previous_episode_count` / `previous_closed_at`: see D28.

All other fields are columns in `00001_create_investigation_schema.sql`. Three fields use API names for columns in related tables: `stop_id`/`trip_id` are `reported_stop.oba_stop_id`/`reported_trip.oba_trip_id`, `vehicle_id` is `vehicle_entity.external_vehicle_id`, and `anomaly_type` is `vehicle_anomaly_type.anomaly_code`. The query filters of the same names match these fields.

### A closed unmatched-stop episode

`GET /v1/unmatched-stop-episodes/4812`

```json
{
  "unmatched_stop_episode_id": 4812,
  "status": "closed",
  "stop_id": "1_75403",
  "agency_id": 3,
  "server_id": 1,
  "opened_at": "2026-10-23T01:00:12Z",
  "last_reported_at": "2026-10-23T05:00:02Z",
  "closed_at": "2026-10-23T05:00:32Z",
  "duration_seconds": 14420,
  "close_reason": "not_reported",
  "previous_episode_count": 2,
  "previous_closed_at": "2026-10-21T06:30:41Z",
  "links": {
    "self": "/v1/unmatched-stop-episodes/4812",
    "reported_stop": "/v1/reported-stops/208",
    "agency": "/v1/agencies/3",
    "server": "/v1/servers/1",
    "opening_response": "/v1/oba-metrics-responses/90211",
    "closing_response": "/v1/oba-metrics-responses/90689",
    "static_contexts": "/v1/unmatched-stop-episodes/4812/static-contexts"
  }
}
```

The response carries `Cache-Control: private, max-age=86400` and a strong `ETag`, because a closed episode does not change except for `previous_episode_count` under retention (D28).

### Its static contexts (GTFS changed while it was open)

`GET /v1/unmatched-stop-episodes/4812/static-contexts`

```json
{
  "items": [
    {
      "stop_metadata_version_id": 7001,
      "source": "watchdog_static_gtfs",
      "static_stop_found": false,
      "stop_name": null,
      "latitude": null,
      "longitude": null,
      "parent_station_id": null,
      "location_type": null,
      "applies_from": "2026-10-23T01:00:12Z",
      "applies_until": "2026-10-23T03:00:00Z",
      "links": { "gtfs_static_version": "/v1/gtfs-static-versions/12" }
    },
    {
      "stop_metadata_version_id": 7140,
      "source": "watchdog_static_gtfs",
      "static_stop_found": true,
      "stop_name": "Main St & 5th Ave",
      "latitude": 47.6105,
      "longitude": -122.3348,
      "parent_station_id": null,
      "location_type": 0,
      "applies_from": "2026-10-23T03:00:00Z",
      "applies_until": "2026-10-23T05:00:32Z",
      "links": { "gtfs_static_version": "/v1/gtfs-static-versions/13" }
    }
  ],
  "links": { "self": "/v1/unmatched-stop-episodes/4812/static-contexts", "episode": "/v1/unmatched-stop-episodes/4812" }
}
```

This is the "OBA had not reloaded yet" case: Watchdog's version 13 contained the stop from 03:00, but OBA kept reporting it until 05:00.

### A paginated episode list

List items use exactly the same representation as the single-resource endpoint (here E15).

`GET /v1/unmatched-stop-episodes?agency_id=3&active_from=2026-10-23T00:00:00Z&active_to=2026-10-24T00:00:00Z&page_size=2`

```json
{
  "items": [
    {
      "unmatched_stop_episode_id": 4815,
      "status": "open",
      "stop_id": "1_10020",
      "agency_id": 3,
      "server_id": 1,
      "opened_at": "2026-10-23T22:41:02Z",
      "last_reported_at": "2026-10-24T09:12:31Z",
      "closed_at": null,
      "duration_seconds": null,
      "close_reason": null,
      "previous_episode_count": 0,
      "previous_closed_at": null,
      "links": {
        "self": "/v1/unmatched-stop-episodes/4815",
        "reported_stop": "/v1/reported-stops/311",
        "agency": "/v1/agencies/3",
        "server": "/v1/servers/1",
        "opening_response": "/v1/oba-metrics-responses/91873",
        "static_contexts": "/v1/unmatched-stop-episodes/4815/static-contexts"
      }
    },
    {
      "unmatched_stop_episode_id": 4812,
      "status": "closed",
      "stop_id": "1_75403",
      "agency_id": 3,
      "server_id": 1,
      "opened_at": "2026-10-23T01:00:12Z",
      "last_reported_at": "2026-10-23T05:00:02Z",
      "closed_at": "2026-10-23T05:00:32Z",
      "duration_seconds": 14420,
      "close_reason": "not_reported",
      "previous_episode_count": 2,
      "previous_closed_at": "2026-10-21T06:30:41Z",
      "links": {
        "self": "/v1/unmatched-stop-episodes/4812",
        "reported_stop": "/v1/reported-stops/208",
        "agency": "/v1/agencies/3",
        "server": "/v1/servers/1",
        "opening_response": "/v1/oba-metrics-responses/90211",
        "closing_response": "/v1/oba-metrics-responses/90689",
        "static_contexts": "/v1/unmatched-stop-episodes/4812/static-contexts"
      }
    }
  ],
  "links": {
    "self": "/v1/unmatched-stop-episodes?agency_id=3&active_from=2026-10-23T00:00:00Z&active_to=2026-10-24T00:00:00Z&page_size=2",
    "next": "/v1/unmatched-stop-episodes?agency_id=3&active_from=2026-10-23T00:00:00Z&active_to=2026-10-24T00:00:00Z&page_size=2&cursor=eyJpZCI6NDgxMn0"
  }
}
```

### A vehicle stale-timestamp episode and its evidence

`GET /v1/vehicle-anomaly-episodes/311`

```json
{
  "vehicle_anomaly_episode_id": 311,
  "status": "closed",
  "anomaly_type": "stale_source_timestamp",
  "vehicle_id": "4021",
  "opened_at": "2026-10-24T15:10:30Z",
  "closed_at": "2026-10-24T15:41:00Z",
  "duration_seconds": 1830,
  "close_reason": "not_present_in_full_dataset",
  "previous_episode_count": 0,
  "previous_closed_at": null,
  "links": {
    "self": "/v1/vehicle-anomaly-episodes/311",
    "vehicle": "/v1/vehicles/77",
    "endpoint": "/v1/vehicle-position-endpoints/2",
    "rule_version": "/v1/vehicle-anomaly-rule-versions/5",
    "opening_response": "/v1/vehicle-position-responses/551203",
    "closing_response": "/v1/vehicle-position-responses/551264",
    "opening_evidence": "/v1/vehicle-position-evidence/98001",
    "evidence": "/v1/vehicle-anomaly-episodes/311/evidence"
  }
}
```

`GET /v1/vehicle-anomaly-episodes/311/evidence`

```json
{
  "items": [
    {
      "vehicle_position_evidence_id": 98001,
      "evidence_role": "opening",
      "observed_at": "2026-10-24T15:10:30Z",
      "incrementality": "FULL_DATASET",
      "feed_entity_id": "veh-4021",
      "agency_id": 3,
      "attribution_reason": null,
      "vehicle_source_time": "2026-10-24T15:07:55Z",
      "latitude": 47.6062,
      "longitude": -122.3321,
      "position_valid": true,
      "position_validation_reason": null,
      "reported_speed_mps": 0.0,
      "computed_speed_mps": null,
      "speed_discrepancy_ratio": null,
      "current_status": 1,
      "trip_id": "1_604815",
      "route_id": "1_100259",
      "trip_start_date": "2026-10-24",
      "trip_start_time_seconds": 26100,
      "schedule_relationship": "SCHEDULED",
      "expected_schedule_state": "expected_inactive",
      "expected_schedule_reason": "after_scheduled_window",
      "expected_window_start": "2026-10-24T14:15:00Z",
      "expected_window_end": "2026-10-24T15:02:00Z",
      "links": {
        "self": "/v1/vehicle-position-evidence/98001",
        "response": "/v1/vehicle-position-responses/551203",
        "gtfs_static_version": "/v1/gtfs-static-versions/13"
      }
    }
  ],
  "links": { "self": "/v1/vehicle-anomaly-episodes/311/evidence", "episode": "/v1/vehicle-anomaly-episodes/311" }
}
```

`observed_at` and `incrementality` are embedded from the evidence's response, so clients do not need a request per item. This example illustrates UC-06. The agency is on Pacific time (UTC−7), so the trip's scheduled window was 07:15–08:02 local (`trip_start_time_seconds` 26100 is 07:15). The reported time, 08:10 local, is after the trip ended; the feed kept a stale entry, and the episode closed when the vehicle left a complete feed. The evidence does not indicate a vehicle failure.

### Episode counts

`GET /v1/episode-counts?agency_id=3&from=2026-10-17T00:00:00Z&to=2026-10-24T00:00:00Z`

```json
{
  "from": "2026-10-17T00:00:00Z",
  "to": "2026-10-24T00:00:00Z",
  "episode_type": null,
  "group_by": null,
  "groups_truncated": false,
  "items": [
    { "episode_type": "unmatched_stop", "opened": 41, "closed": { "not_reported": 35, "agency_unlisted": 2, "agency_removed": 1 }, "open_at_to": 3 },
    { "episode_type": "unmatched_trip", "opened": 112, "closed": { "not_reported": 108, "agency_unlisted": 1, "agency_removed": 1 }, "open_at_to": 2 },
    { "episode_type": "stale_source_timestamp", "opened": 260, "closed": { "fresh_source_timestamp": 201, "not_present_in_full_dataset": 57 }, "open_at_to": 2 },
    { "episode_type": "invalid_coordinate", "opened": 4, "closed": { "coordinates_valid_again": 4 }, "open_at_to": 0 },
    { "episode_type": "stopped_out_of_bounds", "opened": 9, "closed": { "inside_bounding_box": 6, "no_longer_stopped_at_stop": 3 }, "open_at_to": 0 }
  ],
  "links": { "self": "/v1/episode-counts?agency_id=3&from=2026-10-17T00:00:00Z&to=2026-10-24T00:00:00Z" }
}
```

### Grouped episode counts

`GET /v1/episode-counts?agency_id=3&from=2026-10-23T00:00:00Z&to=2026-10-24T00:00:00Z&episode_type=unmatched_stop&group_by=static_found`

```json
{
  "from": "2026-10-23T00:00:00Z",
  "to": "2026-10-24T00:00:00Z",
  "episode_type": "unmatched_stop",
  "group_by": "static_found",
  "items": [
    {
      "value": false,
      "opened": 540,
      "closed": { "not_reported": 12 },
      "open_at_to": 528,
      "links": { "episodes": "/v1/unmatched-stop-episodes?agency_id=3&opened_from=2026-10-23T00:00:00Z&opened_to=2026-10-24T00:00:00Z&static_found=false" }
    },
    {
      "value": true,
      "opened": 61,
      "closed": { "not_reported": 55 },
      "open_at_to": 6,
      "links": { "episodes": "/v1/unmatched-stop-episodes?agency_id=3&opened_from=2026-10-23T00:00:00Z&opened_to=2026-10-24T00:00:00Z&static_found=true" }
    }
  ],
  "groups_truncated": false,
  "links": { "self": "/v1/episode-counts?agency_id=3&from=2026-10-23T00:00:00Z&to=2026-10-24T00:00:00Z&episode_type=unmatched_stop&group_by=static_found" }
}
```

This illustrates UC-15: most of the rise is stops missing from Watchdog's static GTFS, and most are still open.

---

## 6. Implementation decisions

These decisions are final. Implementation issues quote them by identifier, and contributors do not need to make further design choices. Changing one requires updating this section first.

### API

| ID | Decision |
|---|---|
| D1 | **Related resources** are embedded with `?include=`, following the rules in [Including related resources](#including-related-resources). Every to-one link can be included, and so can the to-many links `static_contexts` and `evidence`; no other to-many link can. Each target endpoint registers one batched loader for its resource, and every endpoint linking to it then accepts that include. The response has one top-level `included` object keyed by link URL, with each URL once. There are no per-endpoint include lists. |
| D2 | **Code layout.** Handlers live in a new package `internal/investigation`, in an `InvestigationService` that follows the Service pattern in `CLAUDE.md`: exported methods are thin and delegate to private functions with explicit parameters. `app.Routes` registers the routes. Handlers are named `get<Resource>` and `list<Resources>`. sqlc queries are named `Get<Resource>` and `List<Resources>` and live in `internal/db/queries/<resource>.sql`. |
| D3 | **Filters in SQL.** Each list endpoint is one sqlc query whose optional filters use nullable parameters, in the form `(sqlc.narg('agency_id')::bigint IS NULL OR e.agency_id = sqlc.narg('agency_id'))`. No SQL is built by string concatenation. |
| D4 | **Database access per request.** Each request's reads run in one `REPEATABLE READ READ ONLY` transaction, under a 5-second context timeout. A timeout returns `503` with problem+json `title: "Query timeout"`. |
| D5 | **Representation.** Fields and query parameters are `snake_case`. Fields whose value is null are present with `null`, never omitted. Times are output in UTC with Go's `time.RFC3339Nano` layout. Input times must be RFC 3339 with an explicit offset or `Z`; otherwise the request returns `400`. Collections return no total count. |
| D6 | **Cursor.** The cursor is the base64url encoding, without padding, of the JSON object `{"last_id":N}`, where `N` is the primary key of the last item on the page. Items are ordered by primary key descending. A cursor that fails to decode returns `400`. |
| D7 | **Limits.** `page_size` defaults to 50 and may be at most 200. Window, scope and unknown-parameter rules are those in [Query limits](#query-limits). |
| D8 | **Authentication.** Clients send `Authorization: Bearer <token>`. Watchdog accepts the value of `INVESTIGATION_API_TOKEN` and, when set, `INVESTIGATION_API_TOKEN_NEXT`, so a token can be rotated without downtime. Tokens are compared with `crypto/subtle.ConstantTimeCompare`. A missing or wrong token returns `401` with `WWW-Authenticate: Bearer realm="watchdog-investigation"`. When `INVESTIGATION_API_TOKEN` is unset, the routes are not registered. Tokens are never logged. The API has no CORS headers and no rate limiting. |
| D9 | **API metrics.** Watchdog exports `watchdog_investigation_api_requests_total` (counter; labels `route`, `status`) and `watchdog_investigation_api_request_duration_seconds` (histogram, default buckets; label `route`). `route` is the route template, for example `/v1/unmatched-stop-episodes/:episode_id`, never the request path. Both vectors are wrapped in `tracked(...)` as `CLAUDE.md` requires. |
| D10 | **Resolving names to IDs is the client's job.** A client that knows a server by its base URL and an agency by its OBA agency ID resolves them once with `GET /v1/servers?base_url=` (E02) and `GET /v1/servers/{server_id}/agencies?external_agency_id=` (E04), caches the returned IDs, and uses them afterwards. Other endpoints accept internal IDs only. E02 normalizes `base_url` with the same function Watchdog uses to fill `normalized_base_url`. |
| D11 | **A changed URL is a new identity.** A changed server base URL, vehicle-position source or static source URL creates a new identity row with a new ID. The vehicle-position identity is the server plus its feed source: the SHA-256 hash of the full configured vehicle-position URL, query string included, so feeds that differ only by query string are different sources and therefore different endpoints. History recorded under the old source stays under the old ID. Identities are never merged. |
| D12 | **`configured` flag.** Servers (E02, E03) and vehicle-position endpoints (E06, E07) include a derived boolean `configured`: whether Watchdog's current configuration contains that server or fetches that vehicle-position source. A source whose URL changed, or that a removed feed left, is not configured. |
| D26 | **Grouped counts.** E41 accepts `episode_type` and one `group_by` dimension from the table in Section 4.6. Each group has the ungrouped counts, a `value`, and `links`. At most 200 groups are returned (D22), with `groups_truncated: true` when more exist. `opened_hour` allows a window of at most 7 days. Several dimensions per request are out of scope. |
| D27 | **Every dimension is also a filter.** Each `group_by` dimension has a matching filter on E14, E17 or E24, and each group's `links.episodes` uses it together with `opened_from`/`opened_to`, so a group's `opened` count and its episode list describe the same episodes. |
| D28 | **Recurrence fields.** Every episode has `previous_episode_count`, the number of retained episodes of the same identity that opened before it (for vehicles, the same vehicle and anomaly type), and `previous_closed_at`, when the most recent of those closed, or null. The `recurrence` filter and dimension use `has_previous_episode` when the count is above zero and `no_previous_episode` otherwise. Retention can lower the count on an existing episode. |
| D29 | **Episode views.** Migration `00002` adds the plain views `unmatched_stop_episode_view`, `unmatched_trip_episode_view` and `vehicle_anomaly_episode_view`, described in the schema document. Episode lists, single episodes and E41 read them, so each derived field is defined once. The latest static context and the D28 fields are computed with `LATERAL` subqueries rather than window functions, so filters such as `agency_id` are applied before the per-row lookups. Materialized views are not used unless profiling shows E41 approaching the D4 timeout. |

### Data

| ID | Decision |
|---|---|
| D13 | **No backend type.** Java OBA and Maglev are treated as one system. Watchdog does not store or expose which implementation produced a response. |
| D14 | **Mid-episode evidence.** While a vehicle anomaly episode is open, Watchdog saves a `meaningful_change` evidence row only when the vehicle's `trip_id` or `trip_start_date` differs from the most recently saved evidence row for that episode. Nothing else creates one. |
| D15 | **Reason codes** are fixed and enforced by `CHECK` constraints. `position_validation_reason` (null exactly when `position_valid`): `missing_position`, `non_finite_coordinate`, `placeholder_zero_coordinate`, `latitude_out_of_range`, `longitude_out_of_range`. `attribution_reason`: the `gtfs.AttributionFailureReason` values `missing_vehicle_id`, `missing_route_id`, `unknown_route_id`, `agency_not_reported_by_oba`, `ambiguous_identifier`, `route_trip_conflict`. `expected_schedule_reason`: with state `unknown`, one of `no_trip_descriptor`, `trip_not_in_static_gtfs`, `trip_instance_ambiguous`; with `expected_inactive`, one of `service_not_active_on_date`, `before_scheduled_window`, `after_scheduled_window`; with `expected_active`, `within_scheduled_window`. |
| D16 | **Server removal and retention.** A server removed from the configuration keeps its history, which stays queryable. When the server or one of its vehicle-position feeds leaves the configuration, Watchdog closes that feed's open vehicle-anomaly episodes with `close_reason: feed_removed` (and the affected agency episodes with their removal reasons), so no open episode outlives the feed that produced it. Superseded legacy episodes that predate source-keyed endpoints also close with `feed_removed` because their feed identity was replaced by source-keyed feeds rather than removed. Retention then deletes closed episodes 90 days after `closed_at`, and open episodes of servers that are still configured 90 days after their last observation (`last_reported_at` for unmatched episodes; the newest evidence's response `observed_at` for vehicle episodes). It then deletes static context, responses and identities that nothing references. A retention job runs every 24 hours. |
| D17 | **Speed anomalies** (`reported_speed_plausibility`) are out of scope until a plausibility threshold is approved. |
| D18 | **Recording runs synchronously and never blocks collection.** Recording code lives in a new package `internal/history`, in a `HistoryService` that follows the Service pattern in `CLAUDE.md` and is wired through `app.New`. Each collection step records its history right after it runs, under a 5-second context timeout and following D31 (which decides when a step actually writes), only when `Application.InvestigationDB` is not nil. A failed write is logged and reported to Sentry with the step's `server_name` (and `agency_id`/`agency_name` when agency-scoped) tags, following `CLAUDE.md`; collection then continues. A write that may succeed later is retried; D32 says which failures count as retryable and what happens to the rest. |
| D19 | **Collections scoped to one identity have no default window.** E10, E13 and E23 return every retained episode of one stop, trip or vehicle, newest first, bounded by retention and pagination. E34 returns every retained static version. On these endpoints `active_from`/`active_to` (or `published_from`/`published_to` on E34) are optional and have no 31-day maximum. |
| D20 | **Root stations are stored as values.** `stop_cluster_assignment` stores `root_station_id` and `root_station_name` (the top of the stop's `parent_station` chain) as text, both null when the stop has no station. |
| D21 | **URL normalization.** Server base URLs, vehicle-position URLs and static source URLs are normalized with `utils.SanitizeServerURL` (scheme, host and path; query string and user credentials removed; scheme and host lowercased, because they are case-insensitive, while the path keeps its case) for display and for server and static-source identities. Vehicle-position *feed* identity is the exception (D11): its source key hashes the full configured URL, query string included, so two feeds that differ only by query string stay distinct. Legacy endpoints with no source key still use their normalized URL for the `configured` flag. The E02 `base_url` filter applies `SanitizeServerURL` to its input. |
| D22 | **Collection paging and order.** Paginated by cursor (D6), ordered by primary key descending: E10, E13, E14, E17, E23, E24, E34, E37. Not paginated, because they are bounded by configuration or by one parent resource: E02 (by `server_id` ascending), E04 (`agency_id` ascending), E06 (`endpoint_id` ascending), E08 and E11 (at most one item), E21 (`vehicle_entity_id` ascending), E16 and E19 (`applies_from` ascending), E26 (response `observed_at` ascending, then evidence ID ascending), E30 (`anomaly_code` ascending), E32 (`effective_at` descending), E38 (`open_episode_count` descending, then `cell_id` ascending, unassigned group last), E39 (`created_at` descending), grouped E41 (`opened` descending, then `value` ascending; by time for `opened_hour` and `opened_day`; at most 200 groups). Unpaginated collections reject `page_size` and `cursor` with `400`. |
| D23 | **Parameter edge cases.** A path ID that is not a positive integer returns `404`, because the URI identifies no resource. `active_from` and `active_to` must be given together or not at all; one alone returns `400`, as does `active_from` not earlier than `active_to`. The same applies to `published_from`/`published_to` (E34), `from`/`to` (E41) and `opened_from`/`opened_to`. E38's `at` and the lists' `open_at` must not be in the future. `group_by` without `episode_type`, for a dimension that applies to only some types, returns `400`, as does a dimension that does not apply to the given `episode_type`. |
| D24 | **Trip index for unmatched-trip context.** The schedule compiler in `internal/gtfs/schedule.go` keeps, in each compiled `ScheduleSnapshot`, a map from `trip_id` to `{route_id, service_id, block_id}` read from `trips.txt` (`block_id` is empty when the column or value is absent, and is then stored as null). Recording reads it through `ScheduleStore.LookupTrip(serverKey, tripID)`. |
| D25 | **Expected schedule state.** The schedule compiler also keeps each trip's first departure, last arrival and frequency windows, and `ScheduleStore.ClassifyTrip` implements the algorithm in the schema document's "Expected schedule classification" section. Until that exists, recording writes `expected_schedule_state`, `expected_schedule_reason` and the window as null. |
| D30 | **Failed history writes are counted.** Besides the logging and Sentry report in D18, each failed history write increments `watchdog_investigation_history_write_failures_total` (counter; labels `step`, `server_name`, `server_url`), wrapped in `tracked(...)`. `server_url` is what lets `DeleteSeriesForServer` retire a removed server's series. It lets an observer tell missing recording from missing problems (UC-21). The API does not expose it. |
| D31 | **History is written only when something changes.** Watchdog keeps each server's open episodes in memory, loaded from the database the first time the server is polled after startup, and compares every poll with them. A poll that opens or closes nothing doesn't touch the database at all: no reads, no identity upserts, no writes. Reading or writing PostgreSQL every 30 seconds per server would add steady load while telling an investigator nothing new. The identity functions (`ensureServer` and the others) run only inside a write that opens or closes an episode. An open unmatched episode's `last_reported_at` is tracked in memory and saved for all of a server's open episodes in one statement at most every 10 minutes, a constant rather than a setting. It is also saved when the episode closes, when its server is removed from the configuration, and on clean shutdown, so an episode that will never be polled again keeps an accurate last time. After a crash the saved value can be up to 10 minutes behind; on restart the open episodes are loaded again and tracking continues. The in-memory state changes only after a write commits, so a failed write leaves the difference in place and the next poll records it, with that poll's time. This relies on a single Watchdog instance per database ([ADR 0001](adr/0001-durable-historical-investigation-storage.md)). |
| D32 | **Failed writes are retried only when they can succeed later (#590).** Each failed write is sorted into one of two kinds. **Retryable:** Watchdog couldn't complete the write with the database: the connection couldn't be opened or was lost (a network error, a closed connection, an unexpected end of the stream), the 5-second timeout ran out or the context was canceled, or PostgreSQL reported a transient condition in SQLSTATE classes `08` (connection exception), `40` (transaction rollback, such as a serialization failure or deadlock), `53` (insufficient resources), `57` (operator intervention, such as a shutdown) or `58` (system error), except `08P01` (protocol violation), which fails the same way every time. **Rejected:** everything else. That covers every other error PostgreSQL returns, such as a unique, foreign-key or CHECK constraint violation, and every error from Watchdog's own code. A rejected write means the database refused the data itself, so it would fail the same way on every retry. Retrying it would hold back every write queued behind it for good, since a compacted queue that sees no changes never fills up and drops it, and a static version would report the same error to Sentry every tick. A rejected write is therefore reported once and handled as before retries existed: the next poll reloads the open episodes and records the difference with its own time, and a static version waits for the next publication. Treating an unknown error as rejected is the safe default, because the worst outcome is the behaviour Watchdog had before #590. A retryable OBA metrics poll is kept in a per-server queue and replayed on the next tick, in order and with its own time, after the open episodes are reloaded, so a poll whose commit did reach the database writes nothing the second time. A queued poll holds only what the replay reads: the server time, the API version, the agency IDs, and each recorded agency's unmatched IDs and matched and unmatched counts. A poll that reports the same IDs as the same entry's previous poll is not queued; the previous one keeps the time of the newest repeat and is recorded again at that time, so `last_reported_at` gets it. Two polls are compared only when no poll in between could change the same open episodes, which a server-scoped poll can for every agency of its base URL, so when a server-scoped entry and an agency entry share a base URL and alternate, every poll is queued. A looser rule would record a change at most one poll late, but the strict one is kept. The queue holds at most 100; past that the oldest poll is dropped with its repeats and counted under the `unmatched_poll_dropped` step, so what it reported is recorded with a later time, or not at all when it was gone by then. Because the queue stays short, the bound alone would never remove a poll too large to commit within the timeout, and every poll behind it would wait until a restart. So a poll whose own write runs out of time 3 times is dropped and counted under the same step, and its newest repeat, or else the next poll, records its changes as after a rejected write. A timeout counts only against the poll that started the replay, since one further down may have run out of time because of the polls before it, and a database that can't be reached at all never counts. The fix for a poll that large is to make its write smaller, which #607 did for large sets of unmatched trips. A failed `last_reported_at` save is not a queue entry; the next recorded poll retries it. A retryable static version publication is kept, newest per server, and retried at the start of each tick until it or a newer one commits or is rejected; a retry that fails after a newer publication committed is not kept again. A replay runs under the same 5-second timeout as one write, so a long queue can take several polls to empty. Pending writes are kept in memory only, so a restart loses them. Vehicle-anomaly writes are not retried yet (#595). |

---

## 7. Schema follow-ups for the API

The main list queries filter by agency or anomaly type and page by episode ID descending. Migration `00001` does not index those paths, so migration `00002` adds:

- `unmatched_stop_episode_agency_id_desc` on `unmatched_stop_episode (agency_id, unmatched_stop_episode_id DESC)`, and `unmatched_trip_episode_agency_id_desc`, the same for `unmatched_trip_episode`.
- `vehicle_anomaly_episode_type_id_desc` on `vehicle_anomaly_episode (anomaly_type_id, vehicle_anomaly_episode_id DESC)`.
- `vehicle_position_evidence_agency_response` on `vehicle_position_evidence (agency_id, vehicle_position_response_id)`. A vehicle episode has no agency column; its agency comes from the opening evidence.

Migration `00002` also adds the three episode views (D29). They need no new indexes: the `LATERAL` lookups for the latest static context use the primary keys of `unmatched_stop_episode_metadata` and `unmatched_trip_episode_metadata`, and those for the D28 fields use the existing `unmatched_stop_episode_entity`, `unmatched_trip_episode_entity` and `vehicle_anomaly_episode_entity_type` indexes.

The time-window filter joins each episode to its opening and closing responses' `observed_at`. Both are reached through indexed foreign keys. If profiling shows this join dominates, a later migration can store `opened_at` on the episode rows.

---

## 8. Out of scope

- **Implementation.** Handlers, sqlc queries, auth middleware, route registration and tests come in a later change. Handlers follow the Service and private-function pattern in `CLAUDE.md` and reach the database through `Application.InvestigationDB`.
- **Per-token scopes and `403`.** Add these only if a client other than OBACloud needs restricted access.
- **A combined cross-type timeline.** Typed collections cover every question above.
- **Several `group_by` dimensions in one request.** One dimension per request covers every use case. `GROUPING SETS` can add this later without breaking clients.
- **Write endpoints.** Watchdog is the only writer of investigation data.
- **Schema versioning beyond the `/v1` path.** A breaking change to a representation would ship under `/v2`.
