package main

import (
	"fmt"
	"time"
)

func (s *Server) refreshLaneExpiry(st *AppState, now time.Time) {
	if st == nil {
		return
	}
	switch st.Env {
	case EnvDev, EnvPreview:
		policy := s.lanePolicy(st.Env)
		if policy.RetentionHours > 0 {
			st.ExpiresAt = now.Add(time.Duration(policy.RetentionHours) * time.Hour).UnixMilli()
			return
		}
	}
	st.ExpiresAt = 0
}

const maxLaneExpiry = 30 * 24 * time.Hour

// validateLaneExpiry checks a stop time (unix milliseconds) set by a person.
// Only dev and preview lanes expire; the next deploy or restart starts the
// normal retention period again.
func validateLaneExpiry(env DeployEnv, at int64, now time.Time) error {
	if env != EnvDev && env != EnvPreview {
		return fmt.Errorf("expires_at applies to dev and preview lanes only")
	}
	if at <= now.UnixMilli() || at > now.Add(maxLaneExpiry).UnixMilli() {
		return fmt.Errorf("expires_at must be in the next 30 days, in unix milliseconds")
	}
	return nil
}

func (s *Server) runLaneExpiryWorker() {
	if s == nil || s.db == nil {
		return
	}
	s.expireLanesOnce()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		s.expireLanesOnce()
	}
}

func (s *Server) expireLanesOnce() {
	rows, err := s.db.Query(
		`SELECT app, env, branch
		 FROM app_state
		 WHERE env IN (?, ?) AND COALESCE(expires_at,0) > 0 AND COALESCE(expires_at,0) <= ? AND COALESCE(stopped,0)=0`,
		string(EnvDev), string(EnvPreview), time.Now().UnixMilli(),
	)
	if err != nil {
		return
	}
	defer rows.Close()

	expired := make([]RollbackRequest, 0, 4)
	for rows.Next() {
		var app string
		var env string
		var branch string
		if scanErr := rows.Scan(&app, &env, &branch); scanErr != nil {
			continue
		}
		expired = append(expired, RollbackRequest{App: app, Env: DeployEnv(env), Branch: branch})
	}

	changed := false
	for _, target := range expired {
		if !s.expireLane(target.App, target.Env, target.Branch) {
			continue
		}
		changed = true
		s.auditLog("system", "lane.expire", target.App, fmt.Sprintf("env=%s branch=%s", target.Env, target.Branch))
	}
	if changed {
		s.broadcastSnapshot()
	}
}

// expireLane stops one lane unless it is busy or was renewed since it was listed.
func (s *Server) expireLane(app string, env DeployEnv, branch string) bool {
	release, ok := s.claimLane(app, env, branch)
	if !ok {
		return false
	}
	defer release()
	lock := s.edgeProxyLock(app, env, branch)
	lock.Lock()
	defer lock.Unlock()
	st, err := s.getAppState(app, env, branch)
	if err != nil || st == nil || st.Stopped || st.ExpiresAt <= 0 || st.ExpiresAt > time.Now().UnixMilli() {
		return false
	}
	if err := s.stopStationLane(app, env, branch); err != nil && firstNonEmptyEngine(st.Engine) == EngineStation {
		return false // still serving; the next pass retries
	}
	s.stopDockerAppLane(app, env, branch) // services stop after the app that uses them
	if firstNonEmptyEngine(st.Engine) != EngineStation {
		s.stopLaneServices(app, env, branch)
	} else if s.stopStationServices(app, env, branch) != nil {
		return false
	}
	st.Stopped = true
	st.ExpiresAt = 0
	st.StandbySlot, st.DrainUntil = "", 0
	s.constrainAppState(st)
	return s.saveAppState(st) == nil
}
