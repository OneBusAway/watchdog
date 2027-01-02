package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

type staticFeedLabelKey struct {
	feedURL    string
	serverName string
	serverURL  string
}

func staticFeedLabelKeyFor(server models.ObaServer, feedURL string) staticFeedLabelKey {
	return staticFeedLabelKey{
		feedURL:    utils.SanitizeServerURL(feedURL),
		serverName: server.ServerName,
		serverURL:  utils.SanitizeServerURL(server.ObaBaseURL),
	}
}

func (k staticFeedLabelKey) prometheusLabels() prometheus.Labels {
	return prometheus.Labels{
		"feed_url":    k.feedURL,
		"server_name": k.serverName,
		"server_url":  k.serverURL,
	}
}

type staticFeedHealthRecord struct {
	server      models.ObaServer
	feedURL     string
	observation gtfs.StaticFeedRefreshObservation
	lastSuccess int64
	seq         uint64
}

type StaticFeedHealthStore struct {
	mu      sync.Mutex
	records map[string]staticFeedHealthRecord
	nextSeq uint64
}

func NewStaticFeedHealthStore() *StaticFeedHealthStore {
	return &StaticFeedHealthStore{records: make(map[string]staticFeedHealthRecord)}
}

func staticFeedHealthKey(server models.ObaServer, feedURL string) string {
	return server.ServerKey() + "|" + feedURL
}

func deleteStaticFeedMetricsByKey(key staticFeedLabelKey) {
	labels := key.prometheusLabels()
	GtfsStaticFeedFetchSuccess.DeletePartialMatch(labels)
	GtfsStaticFeedLastAttempt.DeletePartialMatch(labels)
	GtfsStaticFeedLastSuccessfulFetch.DeletePartialMatch(labels)
	GtfsStaticFeedFailureSince.DeletePartialMatch(labels)
	GtfsStaticFeedConservativeMode.DeletePartialMatch(labels)
	GtfsStaticFeedFailureInfo.DeletePartialMatch(labels)
}

func reportStaticFeedHealth(record staticFeedHealthRecord) {
	labels := []string{utils.SanitizeServerURL(record.feedURL), record.server.ServerName, utils.SanitizeServerURL(record.server.ObaBaseURL)}
	observation := record.observation
	GtfsStaticFeedFetchSuccess.WithLabelValues(labels...).Set(boolValue(observation.Success))
	GtfsStaticFeedLastAttempt.WithLabelValues(labels...).Set(float64(observation.AttemptedAt.UTC().Unix()))
	GtfsStaticFeedConservativeMode.WithLabelValues(labels...).Set(boolValue(observation.Conservative))
	if record.lastSuccess > 0 {
		GtfsStaticFeedLastSuccessfulFetch.WithLabelValues(labels...).Set(float64(record.lastSuccess))
	}
	if observation.Success {
		GtfsStaticFeedFailureSince.WithLabelValues(labels...).Set(0)
		return
	}
	if !observation.FailureSince.IsZero() {
		GtfsStaticFeedFailureSince.WithLabelValues(labels...).Set(float64(observation.FailureSince.UTC().Unix()))
	}
	GtfsStaticFeedFailureInfo.WithLabelValues(append(labels, string(observation.Stage), string(observation.Reason))...).Set(1)
}

func (s *StaticFeedHealthStore) Observe(server models.ObaServer, feedURL string, observation gtfs.StaticFeedRefreshObservation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string]staticFeedHealthRecord)
	}
	key := staticFeedHealthKey(server, feedURL)
	currentLabels := staticFeedLabelKeyFor(server, feedURL)
	previous, hasPrevious := s.records[key]
	if hasPrevious {
		if prevLabels := staticFeedLabelKeyFor(previous.server, previous.feedURL); prevLabels != currentLabels {
			deleteStaticFeedMetricsByKey(prevLabels)
		}
	}
	// Clear any prior series sharing the target labels (from this entry or a
	// sibling) so old failure classifications cannot linger after state changes.
	deleteStaticFeedMetricsByKey(currentLabels)

	s.nextSeq++
	record := staticFeedHealthRecord{
		server:      server,
		feedURL:     feedURL,
		observation: observation,
		seq:         s.nextSeq,
	}
	if hasPrevious {
		record.lastSuccess = previous.lastSuccess
	}
	if observation.Success {
		record.lastSuccess = observation.AttemptedAt.UTC().Unix()
	}
	s.records[key] = record
	reportStaticFeedHealth(record)
}

func (s *StaticFeedHealthStore) Reconcile(servers []models.ObaServer) {
	configured := make(map[string]models.ObaServer)
	for _, server := range servers {
		for _, feedURL := range server.GtfsStaticFeeds {
			configured[staticFeedHealthKey(server, feedURL)] = server
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	dirtyLabels := make(map[staticFeedLabelKey]struct{})
	for key, record := range s.records {
		oldLabels := staticFeedLabelKeyFor(record.server, record.feedURL)
		server, ok := configured[key]
		if !ok {
			dirtyLabels[oldLabels] = struct{}{}
			delete(s.records, key)
			continue
		}
		newLabels := staticFeedLabelKeyFor(server, record.feedURL)
		if newLabels != oldLabels {
			dirtyLabels[oldLabels] = struct{}{}
			dirtyLabels[newLabels] = struct{}{}
		}
		record.server = server
		s.records[key] = record
	}

	if len(dirtyLabels) == 0 {
		return
	}

	// If Prometheus scrapes between deletion and re-emission, a shared
	// series can be absent from that scrape even when a sibling survives.
	for labels := range dirtyLabels {
		deleteStaticFeedMetricsByKey(labels)
	}

	// Re-emit the latest surviving observation for any cleared label set so
	// removing or renaming one entry never drops a sibling sharing those labels
	// or depends on Go map iteration order.
	winners := make(map[staticFeedLabelKey]staticFeedHealthRecord)
	for _, record := range s.records {
		labels := staticFeedLabelKeyFor(record.server, record.feedURL)
		if _, affected := dirtyLabels[labels]; !affected {
			continue
		}
		if current, exists := winners[labels]; !exists || record.seq > current.seq {
			winners[labels] = record
		}
	}
	for _, record := range winners {
		reportStaticFeedHealth(record)
	}
}
