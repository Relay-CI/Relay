package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// applyLaneRollout records the desired Lane State before changing the public
// route. If the process stops after the route change but before the state
// write, the durable intent lets the reconciler finish the same transition.
func (s *Server) applyLaneRollout(planned *AppState, switchRoute func() error) error {
	encoded, err := json.Marshal(planned)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO lane_rollout_intents(app,env,branch,planned_state,created_at)
		VALUES(?,?,?,?,?) ON CONFLICT(app,env,branch) DO UPDATE SET
		planned_state=excluded.planned_state,created_at=excluded.created_at`,
		planned.App, string(planned.Env), planned.Branch, string(encoded), time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("record rollout intent: %w", err)
	}
	if err := switchRoute(); err != nil {
		_, _ = s.db.Exec(`DELETE FROM lane_rollout_intents WHERE app=? AND env=? AND branch=?`, planned.App, string(planned.Env), planned.Branch)
		return err
	}
	if err := s.saveAppState(planned); err != nil {
		// Keep the intent and candidate: removing a now-live slot would turn a
		// transient SQLite failure into an outage. The reconciler retries.
		return fmt.Errorf("route changed; Lane State pending reconciliation: %w", err)
	}
	_, err = s.db.Exec(`DELETE FROM lane_rollout_intents WHERE app=? AND env=? AND branch=?`, planned.App, string(planned.Env), planned.Branch)
	if err != nil {
		return fmt.Errorf("Lane State saved; clear rollout intent: %w", err)
	}
	return nil
}

func (s *Server) runRolloutIntentReconciler() {
	for {
		s.reconcileLaneRolloutIntents()
		time.Sleep(10 * time.Second)
	}
}

// rolloutIntentMaxAge bounds how long an intent whose candidate slot is gone is
// kept. Slot names are reused by every rollout, so an abandoned intent left in
// place could later match an unrelated candidate and be applied to it.
const rolloutIntentMaxAge = time.Hour

func (s *Server) reconcileLaneRolloutIntents() {
	rows, err := s.db.Query(`SELECT planned_state, created_at FROM lane_rollout_intents ORDER BY created_at`)
	if err != nil {
		return
	}
	type intent struct {
		planned   AppState
		createdAt int64
	}
	var intents []intent
	for rows.Next() {
		var raw string
		var createdAt int64
		if rows.Scan(&raw, &createdAt) == nil {
			var st AppState
			if json.Unmarshal([]byte(raw), &st) == nil && validDeployTarget(st.App, st.Env, st.Branch) {
				intents = append(intents, intent{planned: st, createdAt: createdAt})
			}
		}
	}
	_ = rows.Close()
	for i := range intents {
		st := &intents[i].planned
		lock := s.edgeProxyLock(st.App, st.Env, st.Branch)
		lock.Lock()
		s.reconcileLaneRolloutIntent(st, intents[i].createdAt)
		lock.Unlock()
	}
}

// rolloutIntentState applies the slot transition recorded in an intent to the
// lane's current row. Everything else on the row is lane configuration that
// may have been edited since the intent was written (hosts, limits, access
// policy, the deployed image), so the intent must not replace it.
func rolloutIntentState(current, planned *AppState) *AppState {
	next := cloneLaneState(current, nil)
	next.ActiveSlot = planned.ActiveSlot
	next.StandbySlot = planned.StandbySlot
	next.DrainUntil = planned.DrainUntil
	next.TrafficSplitPercent = planned.TrafficSplitPercent
	next.RolloutStartedAt = planned.RolloutStartedAt
	next.RolloutDeployID = planned.RolloutDeployID
	next.RolloutStatus = planned.RolloutStatus
	// These describe the socket the live edge proxy was started on.
	next.HostPort = firstNonZero(planned.HostPort, next.HostPort)
	next.ServicePort = firstNonZero(planned.ServicePort, next.ServicePort)
	return &next
}

func (s *Server) reconcileLaneRolloutIntent(intent *AppState, createdAt int64) {
	clearIntent := func() {
		_, _ = s.db.Exec(`DELETE FROM lane_rollout_intents WHERE app=? AND env=? AND branch=?`, intent.App, string(intent.Env), intent.Branch)
	}
	runtime := s.runtimeForEngine(intent.Engine)
	if !runtime.IsRunning(appSlotContainerName(intent.App, intent.Env, intent.Branch, intent.ActiveSlot)) {
		if createdAt > 0 && time.Since(time.UnixMilli(createdAt)) > rolloutIntentMaxAge {
			clearIntent()
		}
		return
	}
	current, err := s.getAppState(intent.App, intent.Env, intent.Branch)
	if errors.Is(err, sql.ErrNoRows) {
		// The lane was deleted; completing the rollout would recreate it.
		clearIntent()
		return
	}
	if err != nil || current == nil {
		return
	}
	if current.ActiveSlot == intent.ActiveSlot && current.StandbySlot == intent.StandbySlot {
		clearIntent()
		return
	}
	planned := rolloutIntentState(current, intent)
	if firstNonEmptyEngine(planned.Engine) == EngineStation {
		err = s.ensurestationEdgeProxy(nil, planned.App, planned.Env, planned.Branch, planned.ActiveSlot, planned.StandbySlot, planned.ServicePort, planned.HostPort, planned.Mode, planned.TrafficMode, planned.PublicHost, false)
	} else {
		err = s.ensureEdgeProxyLocked(nil, planned.App, planned.Env, planned.Branch, appNetworkName(planned.App, planned.Env, planned.Branch), planned.ActiveSlot, planned.StandbySlot, planned.ServicePort, planned.HostPort, planned.Mode, planned.TrafficMode, planned.PublicHost, planned.TrafficSplitPercent, false)
	}
	if err != nil {
		return
	}
	if err = s.saveAppState(planned); err != nil {
		return
	}
	clearIntent()
	s.broadcastSnapshot()
	if planned.StandbySlot != "" && planned.TrafficMode == "session" {
		s.startSessionDrain(planned.App, planned.Env, planned.Branch, planned.ActiveSlot, planned.StandbySlot)
	}
}
