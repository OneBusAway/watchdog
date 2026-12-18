package app

import (
	"slices"
	"sync"

	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// KnownServerSet is Watchdog's memory of the configurations it has seen. It
// holds two spans of them, because the questions a refresh asks need different
// spans of history:
//
//   - keys and staticFeeds: the identities and static-feed configuration of
//     entries in the most recently seen config. A static-feed change needs an
//     immediate refresh even though its ServerKey is unchanged.
//   - everConfiguredURLs: every oba_base_url ever configured, accumulated and
//     never forgotten. That is what makes "which series must not be on
//     /metrics?" answerable on *every* refresh rather than only on the one
//     that happened to see a store key disappear — see DepartedURLs.
//   - everConfiguredNames: every server_name and agency_name each entry has
//     had, accumulated the same way. Names are Prometheus labels but not part
//     of an entry's identity, so this is what tells which series a rename left
//     behind — see RetiredNames.
//
// It is written from the --config-url refresh goroutine while the collection
// goroutine reads the stores, so it is mutex-guarded like the other shared
// stores.
type KnownServerSet struct {
	mu                  sync.RWMutex
	keys                map[string]bool
	staticFeeds         map[string][]string
	staticNames         map[string]string
	everConfiguredURLs  map[string]bool
	everConfiguredNames map[string]map[entryNames]bool
}

// entryNames is the pair of display names one config entry carries. Both are
// metric labels; neither is part of the entry's ServerKey.
type entryNames struct {
	serverName string
	agencyName string
}

// NewKnownServerSet creates a set seeded with the given servers. Seeding it
// with the boot-time configuration is what keeps the first refresh after
// start-up from re-downloading every bundle the process just fetched, and it
// is what lets the first refresh retire a server that was configured at boot
// and dropped before Watchdog ever recorded a config of its own.
func NewKnownServerSet(servers []models.ObaServer) *KnownServerSet {
	set := &KnownServerSet{
		keys:                make(map[string]bool, len(servers)),
		staticFeeds:         make(map[string][]string, len(servers)),
		staticNames:         make(map[string]string, len(servers)),
		everConfiguredURLs:  make(map[string]bool, len(servers)),
		everConfiguredNames: make(map[string]map[entryNames]bool, len(servers)),
	}
	set.Diff(servers)
	return set
}

// Diff returns the servers that were not in the previously
// recorded set, in configuration order, and replaces the recorded set with the
// identities given here. An entry repeated within one config is reported at
// most once.
//
// It also folds this configuration's base URLs and names into the accumulating
// ever-configured memory, so recording a configuration by either entry point
// leaves the set complete.
func (s *KnownServerSet) Diff(servers []models.ObaServer) []models.ObaServer {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.rememberURLs(servers)
	s.rememberNames(servers)

	current := make(map[string]bool, len(servers))
	currentStaticFeeds := make(map[string][]string, len(servers))
	currentStaticNames := make(map[string]string, len(servers))
	var added []models.ObaServer
	for _, server := range servers {
		key := server.ServerKey()
		if current[key] {
			continue
		}
		current[key] = true
		currentStaticFeeds[key] = append([]string(nil), server.GtfsStaticFeeds...)
		currentStaticNames[key] = server.ServerName + "\x00" + server.AgencyName
		if !s.keys[key] || !slices.Equal(s.staticFeeds[key], server.GtfsStaticFeeds) || s.staticNames[key] != currentStaticNames[key] {
			added = append(added, server)
		}
	}
	s.keys = current
	s.staticFeeds = currentStaticFeeds
	s.staticNames = currentStaticNames
	return added
}

// DepartedURLs records the base URLs of the given configuration and returns
// every base URL this set has ever recorded that the given configuration does
// not contain.
//
// Answering from an accumulating memory rather than from "which store keys
// went away this time" is what makes series retirement self-healing. A
// collection tick snapshots the server list at its top, so a config refresh
// can land mid-tick and the in-flight tick can write a departed server's
// gauges again after they were retired. When that write is a failed ping it
// touches no store at all, so a store-driven prune never notices and the
// series stays on /metrics frozen at 0 forever. Reporting the departure on
// every refresh instead means the resurrected series is retired by the next
// one, roughly a minute later, whatever resurrected it.
//
// Memory bound: one map entry per distinct sanitized oba_base_url ever
// configured in this process's lifetime. Entries are never dropped — dropping
// one is exactly what re-opens the race — so the set grows only when an
// operator configures a base URL that has never been configured before, and
// is bounded in practice by the size of the deployment's server roster.
//
// TODO: if long-lived processes ever make this memory matter, add a cleanup
// method that forgets URLs absent from the config for a long time. That needs
// a last-configured time per URL, and the cutoff must be far longer than a
// collection tick so an in-flight tick cannot re-create a forgotten series.
func (s *KnownServerSet) DepartedURLs(servers []models.ObaServer) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.rememberURLs(servers)

	configured := make(map[string]bool, len(servers))
	for _, server := range servers {
		configured[utils.SanitizeServerURL(server.ObaBaseURL)] = true
	}

	var departed []string
	for serverURL := range s.everConfiguredURLs {
		if !configured[serverURL] {
			departed = append(departed, serverURL)
		}
	}
	return departed
}

// rememberURLs adds the sanitized base URL of each server to the accumulating
// memory. The caller must hold s.mu. A blank URL is skipped: oba_base_url is
// required, so a blank one identifies no server, and remembering it would
// report a phantom departure on every later refresh whose only effect is to
// scan every metric vector for series whose server_url is literally empty.
func (s *KnownServerSet) rememberURLs(servers []models.ObaServer) {
	for _, server := range servers {
		if serverURL := utils.SanitizeServerURL(server.ObaBaseURL); serverURL != "" {
			s.everConfiguredURLs[serverURL] = true
		}
	}
}

// rememberNames adds each entry's names to the accumulating memory. The caller
// must hold s.mu.
func (s *KnownServerSet) rememberNames(servers []models.ObaServer) {
	for _, server := range servers {
		key := server.ServerKey()
		if s.everConfiguredNames[key] == nil {
			s.everConfiguredNames[key] = make(map[entryNames]bool)
		}
		s.everConfiguredNames[key][entryNames{server.ServerName, server.AgencyName}] = true
	}
}

// retiredNames lists the names that configured base URLs no longer use, split
// by how much of the server's series each one covers.
type retiredNames struct {
	// servers are server names no entry on the base URL uses any more.
	servers []retiredServerName
	// entries are server names one entry gave up while another entry on the
	// same base URL still uses them, so only that entry's own series are old.
	entries []retiredEntryName
	// agencies are agency names an agency-scoped entry gave up.
	agencies []retiredAgencyName
}

type retiredServerName struct {
	serverURL  string
	serverName string
}

type retiredEntryName struct {
	server     models.ObaServer // the entry as configured now
	serverName string
}

type retiredAgencyName struct {
	serverURL  string
	agencyID   string
	agencyName string
}

// RetiredNames records the names in the given configuration and returns every
// name it has replaced on a base URL that is still configured. Base URLs that
// left the configuration are DepartedURLs' concern, and agencies that left are
// retired by their removed store keys.
//
// Like DepartedURLs it answers from an accumulating memory on every refresh,
// because a collection tick already running when a rename lands can write the
// old name again after its series were deleted. A name that comes back into
// use is no longer reported. Memory is bounded by the distinct names each
// entry is ever given.
func (s *KnownServerSet) RetiredNames(servers []models.ObaServer) retiredNames {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.rememberNames(servers)

	namesOnURL := make(map[string]map[string]bool)
	entries := make(map[string][]models.ObaServer, len(servers))
	for _, server := range servers {
		serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
		if namesOnURL[serverURL] == nil {
			namesOnURL[serverURL] = make(map[string]bool)
		}
		namesOnURL[serverURL][server.ServerName] = true
		entries[server.ServerKey()] = append(entries[server.ServerKey()], server)
	}

	serverNames := make(map[retiredServerName]bool)
	var retired retiredNames
	for key, names := range s.everConfiguredNames {
		serverURL, agencyID, ok := models.ParseServerKey(key)
		if !ok || namesOnURL[serverURL] == nil {
			continue
		}
		configured := entries[key]
		oldServerNames := make(map[string]bool)
		oldAgencyNames := make(map[string]bool)
		for name := range names {
			if !namesOnURL[serverURL][name.serverName] {
				serverNames[retiredServerName{serverURL, name.serverName}] = true
			} else if !slices.ContainsFunc(configured, func(server models.ObaServer) bool {
				return server.ServerName == name.serverName
			}) {
				oldServerNames[name.serverName] = true
			}
			if !slices.ContainsFunc(configured, func(server models.ObaServer) bool {
				return server.AgencyName == name.agencyName
			}) {
				oldAgencyNames[name.agencyName] = true
			}
		}
		if len(configured) == 0 {
			continue
		}
		for name := range oldServerNames {
			retired.entries = append(retired.entries, retiredEntryName{configured[0], name})
		}
		if agencyID == "" {
			continue
		}
		for name := range oldAgencyNames {
			retired.agencies = append(retired.agencies, retiredAgencyName{serverURL, agencyID, name})
		}
	}
	for name := range serverNames {
		retired.servers = append(retired.servers, name)
	}
	return retired
}

// NewlyAddedServers returns the entries of a freshly loaded configuration that
// were not in the configuration seen before it, and records the new set.
//
// Newcomer-ness is a property of the configuration, not of the stores: the
// config refresh fires its callback on every successful load, not only when
// the config changed, so asking "does this server have a bundle yet?" makes a
// server whose download keeps failing — or a server-scoped entry whose feeds
// declare no agency, which stores nothing at all — a newcomer forever, and
// spawns a duplicate download goroutine every minute. Diffing the config
// reports each addition exactly once.
//
// Identity is models.ObaServer.ServerKey(), matching the ownership rules
// PruneStaleServers follows: an agency-scoped entry is one key, so a second
// agency added on an already-configured base URL is correctly seen as new,
// while a server-scoped entry is identified by its base URL alone.
func (app *Application) NewlyAddedServers(updated []models.ObaServer) []models.ObaServer {
	return app.KnownServers.Diff(updated)
}
