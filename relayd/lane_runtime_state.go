package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// State a lane needs beyond app_state: which port each running slot really
// listens on, which readiness check an image expects, and drains that must
// survive a relayd restart.

func migrateStationCredentialUse(tx *sql.Tx) error {
	// Databases provisioned by an earlier release hold data, so they count as
	// initialized: their volume must exist before they start again.
	if err := ensureSQLiteColumn(tx, sqliteColumn{table: "station_database_credentials", name: "initialized", definition: "INTEGER NOT NULL DEFAULT 0"}); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE station_database_credentials SET initialized=1`)
	return err
}

func migrateSlotRuntimeState(tx *sql.Tx) error {
	for _, column := range []sqliteColumn{
		{table: "lane_topology", name: "slot_ports", definition: "TEXT NOT NULL DEFAULT '{}'"},
		{table: "lane_variants", name: "port", definition: "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := ensureSQLiteColumn(tx, column); err != nil {
			return err
		}
	}
	return execSQLiteStatements(tx, []string{
		// Pin what is running now to the port it was started with.
		`INSERT OR IGNORE INTO lane_topology (app, env, branch)
		 SELECT app, env, branch FROM app_state WHERE COALESCE(service_port,0) > 0`,
		`UPDATE lane_topology SET slot_ports=(SELECT json_object('blue', a.service_port, 'green', a.service_port)
		   FROM app_state a WHERE a.app=lane_topology.app AND a.env=lane_topology.env AND a.branch=lane_topology.branch)
		 WHERE EXISTS (SELECT 1 FROM app_state a WHERE a.app=lane_topology.app AND a.env=lane_topology.env
		   AND a.branch=lane_topology.branch AND COALESCE(a.service_port,0) > 0)`,
		`UPDATE lane_variants SET port=COALESCE((SELECT a.service_port FROM app_state a
		   WHERE a.app=lane_variants.app AND a.env=lane_variants.env AND a.branch=lane_variants.branch),0)`,
		`CREATE TABLE IF NOT EXISTS image_runtime (
			image TEXT PRIMARY KEY,
			readiness_path TEXT,
			service_port INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
	})
}

// slotPort is the port the containers of slot were started on. The lane's
// service_port can change in settings while both slots keep running, so it is
// only the fallback for slots nothing was recorded for.
func (s *Server) slotPort(app string, env DeployEnv, branch string, slot string, fallback int) int {
	if s != nil && s.db != nil && slot != "" {
		var port sql.NullInt64
		err := s.db.QueryRow(`SELECT json_extract(slot_ports, '$.' || ?) FROM lane_topology WHERE app=? AND env=? AND branch=?`,
			slot, app, string(env), branch).Scan(&port)
		if err == nil && port.Int64 > 0 {
			return int(port.Int64)
		}
	}
	return firstNonZero(fallback, 3000)
}

func (s *Server) setSlotPort(app string, env DeployEnv, branch string, slot string, port int) error {
	return s.updateLaneTopology(app, env, branch, `slot_ports=json_set(slot_ports, '$.' || ?, ?)`, slot, firstNonZero(port, 3000))
}

// updateLaneTopology changes single fields in one statement, so a scale
// request and a rollout on the same lane cannot undo each other.
func (s *Server) updateLaneTopology(app string, env DeployEnv, branch string, set string, args ...any) error {
	if s == nil || s.db == nil {
		return nil
	}
	defer s.edgeRoutesChanged()
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO lane_topology (app, env, branch) VALUES (?, ?, ?)`, app, string(env), branch); err != nil {
		return err
	}
	args = append(args, time.Now().UnixMilli(), app, string(env), branch)
	_, err := s.db.Exec(`UPDATE lane_topology SET `+set+`, updated_at=? WHERE app=? AND env=? AND branch=?`, args...)
	return err
}

func normalizeReadinessPath(raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path != "" && (!strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "?#")) {
		return "", fmt.Errorf("readiness_path must be an absolute path without query or fragment")
	}
	return path, nil
}

// The readiness path belongs to the code in an image, not to the lane: after a
// rollback the older image must be checked on the path it was built with.
func (s *Server) saveImageReadiness(image, path string) error {
	_, err := s.db.Exec(`INSERT INTO image_runtime(image, readiness_path, updated_at) VALUES(?,?,?)
		ON CONFLICT(image) DO UPDATE SET readiness_path=excluded.readiness_path, updated_at=excluded.updated_at`, image, path, time.Now().UnixMilli())
	return err
}

func (s *Server) recordedImageReadiness(image string) (path string, known bool) {
	if s == nil || s.db == nil {
		return "", false
	}
	err := s.db.QueryRow(`SELECT readiness_path FROM image_runtime WHERE image=? AND readiness_path IS NOT NULL`, image).Scan(&path)
	return path, err == nil
}

// saveImagePort records the port an image answered on, so a rollback to it
// works after the lane moved to another port.
func (s *Server) saveImagePort(image string, port int) {
	if s == nil || s.db == nil || port <= 0 {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO image_runtime(image, service_port, updated_at) VALUES(?,?,?)
		ON CONFLICT(image) DO UPDATE SET service_port=excluded.service_port, updated_at=excluded.updated_at`, image, port, time.Now().UnixMilli())
}

func (s *Server) imagePort(image string, fallback int) int {
	var port int
	_ = s.db.QueryRow(`SELECT service_port FROM image_runtime WHERE image=?`, image).Scan(&port)
	return firstNonZero(port, fallback)
}

// imageReadinessPath finds the check for an image that is started again
// without a build. Images from before paths were recorded use the lane's
// workspace, which only matches the image the lane is running now.
func (s *Server) imageReadinessPath(app string, env DeployEnv, branch string, image string) string {
	if path, known := s.recordedImageReadiness(image); known {
		return path
	}
	if s == nil || s.db == nil {
		return ""
	}
	if st, err := s.getAppState(app, env, branch); err != nil || st == nil || st.CurrentImage != image {
		return ""
	}
	cfg, err := readRelayConfig(s.workspaceRepoDir(app, env, branch))
	if err != nil || cfg == nil {
		return ""
	}
	path, _ := normalizeReadinessPath(cfg.ReadinessPath)
	return path
}

// ─── Drains ──────────────────────────────────────────────────────────────────

// scheduleLaneDrain finishes retiring the standby slot recorded in st. The
// slot and its deadline are stored with the lane, so this also picks up a
// drain that a relayd restart interrupted.
func (s *Server) scheduleLaneDrain(st *AppState) {
	active, old := normalizeActiveSlot(st.ActiveSlot), normalizeActiveSlot(st.StandbySlot)
	if st.Stopped || active == "" || old == "" || active == old || st.RolloutStatus == "monitoring" {
		return
	}
	if st.TrafficMode == "session" {
		s.startSessionDrain(st.App, st.Env, st.Branch, active, old)
		return
	}
	// Never zero: a Station cleanup without a wait runs inline and takes the
	// lane lock, which the caller may hold.
	wait := max(time.Until(time.UnixMilli(st.DrainUntil)), time.Second)
	mode := firstNonEmpty(st.Mode, "port")
	if firstNonEmptyEngine(st.Engine) == EngineStation {
		s.cleanupstationStandbySlotAfter(st.App, st.Env, st.Branch, active, old, st.ServicePort, st.HostPort, mode, st.TrafficMode, st.PublicHost, wait)
		return
	}
	s.cleanupStandbySlotAfter(st.App, st.Env, st.Branch, active, old, st.ServicePort, st.HostPort, mode, st.TrafficMode, st.PublicHost, wait)
}

// resumeLaneDrains restarts the drain timers lost with the previous process.
// Session drains and canary watches have their own recovery.
func (s *Server) resumeLaneDrains() error {
	rows, err := s.db.Query(`SELECT app, env, branch FROM app_state
		WHERE COALESCE(stopped,0)=0 AND COALESCE(active_slot,'') != ''
		  AND (COALESCE(standby_slot,'') != '' OR mode IN ('tcp','udp','tcp+udp','turn'))
		  AND COALESCE(traffic_mode,'') != 'session'`)
	if err != nil {
		return err
	}
	type lane struct {
		app, branch string
		env         DeployEnv
	}
	var lanes []lane
	for rows.Next() {
		var l lane
		var env string
		if err := rows.Scan(&l.app, &env, &l.branch); err != nil {
			_ = rows.Close()
			return err
		}
		l.env = DeployEnv(env)
		lanes = append(lanes, l)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, l := range lanes {
		st, err := s.getAppState(l.app, l.env, l.branch)
		if err != nil || st == nil {
			continue
		}
		if directMode(st.Mode) {
			go s.resumeDirectDrain(st)
			continue
		}
		s.scheduleLaneDrain(st)
	}
	return nil
}

// Direct services do not record a standby slot. Whatever still runs in the
// other slot is a previous release that was draining, or a candidate that
// never took over.
func (s *Server) resumeDirectDrain(st *AppState) {
	old := nextActiveSlot(st.ActiveSlot)
	rt := s.runtimeForEngine(st.Engine)
	if rt == nil || !rt.IsRunning(appSlotContainerName(st.App, st.Env, st.Branch, old)) {
		return
	}
	proxy := s.getDirectProxy(st.App, st.Env, st.Branch)
	req := DeployRequest{App: st.App, Env: st.Env, Branch: st.Branch, Mode: st.Mode, DirectProxy: &proxy}
	if firstNonEmptyEngine(st.Engine) == EngineStation {
		s.retireStationTCP(req, old)
		return
	}
	s.retireDirectSlot(req, old, time.Duration(max(proxy.DrainSeconds, 1))*time.Second)
}

// ─── Station lanes and their services ────────────────────────────────────────

// stopStationServices stops the lane's own Station companions. Their volumes,
// credentials and service rows stay, so starting the lane brings back the same
// databases. Companions of other lanes and Docker services are not touched.
func (s *Server) stopStationServices(app string, env DeployEnv, branch string) error {
	if s.stationRuntime == nil {
		return nil
	}
	services, err := s.getProjectServices(app, string(env), branch)
	if err != nil {
		return fmt.Errorf("load Station services: %w", err)
	}
	var errs []error
	for _, svc := range services {
		if stationOwnsService(svc) {
			errs = append(errs, s.stopStationContainer(svc.Container))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) stopStationContainer(name string) error {
	if station, ok := s.stationRuntime.(*StationRuntime); ok {
		return station.stop(name)
	}
	s.stationRuntime.Remove(name)
	if s.stationRuntime.IsRunning(name) {
		return fmt.Errorf("Station could not stop %s; it is still running", name)
	}
	return nil
}

// clearStationLane stops everything Station runs for a lane: the app first,
// so its databases can shut down without open connections.
func (s *Server) clearStationLane(app string, env DeployEnv, branch string) error {
	if s.stationRuntime == nil {
		return nil
	}
	if err := s.stopStationLane(app, env, branch); err != nil {
		return err
	}
	return s.stopStationServices(app, env, branch)
}

// removeLaneVolumes deletes named volumes on both engines and reports the ones
// Station kept.
func (s *Server) removeLaneVolumes(volumes map[string]struct{}) (warnings []string) {
	for volume := range volumes {
		s.runtime.RemoveVolume(volume)
		if station, ok := s.stationRuntime.(*StationRuntime); ok {
			if err := station.removeVolume(volume); err != nil {
				warnings = append(warnings, err.Error())
			}
		} else if s.stationRuntime != nil {
			s.stationRuntime.RemoveVolume(volume)
		}
	}
	return warnings
}

// retainedVolumeWarnings names data that deleting a lane does not delete:
// Station databases, and Docker databases from before a switch to Station.
func (s *Server) retainedVolumeWarnings(app string, env DeployEnv, branch string, services []ProjectService, removed map[string]struct{}) (warnings []string) {
	for _, svc := range services {
		if stationOwnsService(svc) && svc.Volume != "" && svc.Env == string(env) && svc.Branch == branch {
			warnings = append(warnings, fmt.Sprintf("the data of %s was kept in Station volume %s", svc.Name, svc.Volume))
		}
	}
	if docker, ok := s.runtime.(*DockerRuntime); ok {
		prefix := fmt.Sprintf("relay__%s__%s__%s__svc__", safe(app), safe(string(env)), safe(branch))
		for _, name := range docker.volumesWithPrefix(prefix) {
			if _, gone := removed[name]; !gone {
				warnings = append(warnings, fmt.Sprintf("Docker volume %s from before the engine switch was kept; delete it with: docker volume rm %s", name, name))
			}
		}
	}
	return warnings
}

func (r *DockerRuntime) volumesWithPrefix(prefix string) (names []string) {
	out, err := exec.Command("docker", "volume", "ls", "-q", "--filter", "name="+prefix).Output()
	if err != nil {
		return nil
	}
	for _, name := range strings.Fields(string(out)) {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	return names
}

// guardStationVolume refuses to start a database that already held data on a
// volume that is gone, because the image would create an empty one.
func guardStationVolume(initialized bool, service, volume string, exists func(string) (bool, error)) error {
	if !initialized {
		return nil
	}
	ok, err := exists(volume)
	if err != nil {
		return fmt.Errorf("cannot confirm the data of %s: %w", service, err)
	}
	if !ok {
		return fmt.Errorf("the data volume of %s (%s) is missing or empty, so it was not started as an empty database; restore Station's storage directory, or remove the service and add it again to start empty", service, volume)
	}
	return nil
}

func (s *Server) stationDatabaseInitialized(volume string) (bool, error) {
	var initialized bool
	err := s.db.QueryRow(`SELECT initialized FROM station_database_credentials WHERE volume=?`, volume).Scan(&initialized)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return initialized, err
}

// forgetMissingStationVolume runs when a user removes a service. If its data
// is confirmed gone, the record of it goes too and a new service may start
// empty. Existing data keeps its credentials.
func (s *Server) forgetMissingStationVolume(svc ProjectService) {
	if !stationOwnsService(svc) || svc.Volume == "" {
		return
	}
	a, err := getStationAgent()
	if err != nil || a == nil {
		return
	}
	if exists, err := a.volume("GET", svc.Volume); err == nil && !exists {
		_, _ = s.db.Exec(`DELETE FROM station_database_credentials WHERE volume=?`, svc.Volume)
	}
}

// warnDockerDataNotCopied names Docker data a new Station database does not
// contain.
func (s *Server) warnDockerDataNotCopied(log func(string, ...any), app string, env DeployEnv, branch string, services []ServiceConfig) {
	docker, ok := s.runtime.(*DockerRuntime)
	if !ok || log == nil {
		return
	}
	for _, svc := range services {
		svc = normalizeServiceConfig(svc)
		if !serviceShouldRun(svc) || svc.Type == "custom" {
			continue
		}
		used, err := s.stationDatabaseInitialized(stationServiceID(app, env, branch, svc) + "-" + svc.Type + "-data")
		if err != nil || used {
			continue
		}
		volume := fmt.Sprintf("relay__%s__%s__%s__svc__%s_data", safe(app), safe(string(env)), safe(branch), safe(svc.Name))
		if docker.volumeExists(volume) {
			log("warning: %s starts as a new, empty Station database. Its Docker data is NOT copied and stays in Docker volume %s", svc.Name, volume)
		}
	}
}

func (r *DockerRuntime) volumeExists(name string) bool {
	return exec.Command("docker", "volume", "inspect", name).Run() == nil
}
