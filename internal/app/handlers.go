package app

import (
	"encoding/json"
	"net/http"
)

// HealthStatus defines the structure of the JSON response returned by the
// application's health check endpoint (/v1/healthcheck).
//
// It provides metadata about the application's current operational status,
// including availability, deployment context, versioning, and runtime readiness.
// This structure is used to inform load balancers, orchestration tools (e.g., Kubernetes),
// monitoring systems, and operators about the application's health and deployability.
//
// Fields:
//   - Status: "available" when Ready is true, "unavailable" otherwise. The two
//     fields always agree; Status is the human-readable form of Ready.
//   - Environment: The current environment in which the app is running (e.g., "development", "staging","production").
//   - Version: The application version string, useful for deployment tracking.
//   - Servers: The number of OBA (OneBusAway) backend servers currently configured and used.
//   - Ready: A boolean flag indicating whether the application is ready to serve traffic.
//     The application is considered "ready" if at least one backend server is configured.
//     It can be false with --config-url, when the remote config was unreachable, invalid
//     or empty at startup; Watchdog keeps running and becomes ready once a refresh succeeds.
//
// This struct is constructed and serialized to JSON by the `healthcheckHandler`,
// and it plays a central role in operational observability and readiness checks.
type HealthStatus struct {
	Status      string `json:"status"`
	Environment string `json:"environment"`
	Version     string `json:"version"`
	Servers     int    `json:"servers"`
	Ready       bool   `json:"ready"`
}

// healthcheckHandler responds with a JSON representation of the application's health status.
//
// The response includes the application's availability status, environment, version,
// number of configured servers, and readiness (true if at least one server is configured).
// When ready, it responds with HTTP 200 OK and "status": "available". If no servers are
// configured, it responds with HTTP 503 Service Unavailable and "status": "unavailable":
// having no servers is usually temporary, so clients and orchestrators should retry.
func (app *Application) healthcheckHandler(w http.ResponseWriter, r *http.Request) {
	numServers := len(app.ConfigService.Config.GetServers())

	ready := numServers > 0 // Consider ready if at least one server is configured

	availability := "unavailable"
	if ready {
		availability = "available"
	}

	status := HealthStatus{
		Status:      availability,
		Environment: app.ConfigService.Config.Env,
		Version:     app.Version,
		Servers:     numServers,
		Ready:       ready,
	}

	w.Header().Set("Content-Type", "application/json")
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	if err := json.NewEncoder(w).Encode(status); err != nil {
		app.Logger.Warn("failed to write healthcheck response", "error", err)
	}
}
