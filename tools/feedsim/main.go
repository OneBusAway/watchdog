// Command feedsim serves simulated transit feeds for testing feed consumers
// such as Watchdog: a static GTFS zip, GTFS-Realtime vehicle positions and
// trip updates, and the parts of the OneBusAway REST API that consumers call.
// Each scenario file describes an agency and a timeline of phases that inject
// faults, so a test can produce an incident on demand instead of waiting for
// one. See README.md.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	dir := flag.String("scenarios", "scenarios", "directory of scenario YAML files")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	scenarios, err := LoadScenarios(*dir)
	if err != nil {
		logger.Error("loading scenarios", "error", err)
		os.Exit(1)
	}
	logger.Info("feedsim ready", "addr", *addr, "scenarios", sortedNames(scenarios))

	srv := &http.Server{
		Addr:              *addr,
		Handler:           NewSimulator(scenarios, logger),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
