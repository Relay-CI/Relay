package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// Everything a session request needs on its way to the app without a query,
// a subprocess or a new connection.

// edgeTransport keeps enough idle connections for concurrent visitors of one
// app. Go's default of two reconnects for almost every request under load.
// Idle connections close before common app servers drop them (Node: 5 s), so a
// request that cannot be repeated does not land on a closing connection.
var edgeTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.MaxIdleConns = 0
	t.MaxIdleConnsPerHost = 256
	t.IdleConnTimeout = 4 * time.Second
	t.DisableCompression = true
	return t
}()

type copyBufferPool struct{ sync.Pool }

func (p *copyBufferPool) Get() []byte {
	if b, ok := p.Pool.Get().(*[]byte); ok {
		return *b
	}
	return make([]byte, 32*1024)
}
func (p *copyBufferPool) Put(b []byte) { p.Pool.Put(&b) }

var edgeCopyBuffers copyBufferPool

// edgeRoute is a lane's settings and slot ports as of one generation. Writers
// call edgeRoutesChanged; the expiry only bounds a writer that forgot to.
type edgeRoute struct {
	generation uint64
	expires    time.Time
	state      *AppState // shared, read only
	cookieName string
	ports      map[string]int
}

func (s *Server) edgeRoutesChanged() { s.edgeRouteGeneration.Add(1) }

func (s *Server) edgeRouteFor(app string, env DeployEnv, branch string) (*edgeRoute, error) {
	key := app + "\x00" + string(env) + "\x00" + branch
	// Read before the query: a write during it makes this entry stale.
	generation := s.edgeRouteGeneration.Load()
	if cached, ok := s.edgeRoutes.Load(key); ok {
		if route := cached.(*edgeRoute); route.generation == generation && time.Now().Before(route.expires) {
			return route, nil
		}
	}
	st, err := s.getAppState(app, env, branch)
	if err != nil || st == nil {
		s.edgeRoutes.Delete(key)
		return nil, err
	}
	route := &edgeRoute{cookieName: edgeCookieName(app, env, branch), generation: generation, expires: time.Now().Add(time.Second), state: st, ports: map[string]int{}}
	for _, slot := range []string{st.ActiveSlot, st.StandbySlot} {
		if slot = normalizeActiveSlot(slot); slot != "" {
			route.ports[slot] = s.slotPort(app, env, branch, slot, st.ServicePort)
		}
	}
	s.edgeRoutes.Store(key, route)
	return route, nil
}

// Presence is answered from memory and written behind in batches: a visitor
// without cookies is a new session on every request. Losing the last batch in
// a crash only means that those visitors are pinned again on their next request.
const (
	edgePresenceFlushDelay = 200 * time.Millisecond
	edgePresenceCacheSize  = 10000
	edgePresenceKeep       = 24 * time.Hour
)

type edgePresenceRow struct {
	edgePresenceSession
	App, Branch string
	Env         DeployEnv
}

type edgePresenceStore struct {
	mu            sync.Mutex
	recent, older map[string]edgePresenceRow
	dirty         map[string]edgePresenceRow
	scheduled     bool
	failures      int
	flushMu       sync.Mutex
	pruned        time.Time
}

// remember needs mu. Two generations bound memory without tracking use.
func (p *edgePresenceStore) remember(row edgePresenceRow) {
	if len(p.recent) >= edgePresenceCacheSize {
		p.older, p.recent = p.recent, nil
	}
	if p.recent == nil {
		p.recent = map[string]edgePresenceRow{}
	}
	p.recent[row.ID] = row
}

// lookup needs mu.
func (p *edgePresenceStore) lookup(id string) (edgePresenceRow, bool) {
	for _, rows := range []map[string]edgePresenceRow{p.recent, p.dirty, p.older} {
		if row, ok := rows[id]; ok {
			return row, true
		}
	}
	return edgePresenceRow{}, false
}

func (s *Server) edgePresenceSession(app string, env DeployEnv, branch string, id string) (*edgePresenceSession, error) {
	if id == "" || len(id) > 64 {
		return nil, nil
	}
	p := &s.edgePresence
	p.mu.Lock()
	row, ok := p.lookup(id)
	p.mu.Unlock()
	if !ok {
		row = edgePresenceRow{App: app, Env: env, Branch: branch}
		err := s.db.QueryRow(`SELECT id,slot,last_seen_at FROM edge_presence WHERE id=? AND app=? AND env=? AND branch=?`,
			id, app, string(env), branch).Scan(&row.ID, &row.Slot, &row.LastSeen)
		if err == sql.ErrNoRows {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		if newer, ok := p.lookup(id); ok {
			row = newer
		} else {
			p.remember(row)
		}
		p.mu.Unlock()
	}
	if row.App != app || row.Env != env || row.Branch != branch {
		return nil, nil
	}
	rec := row.edgePresenceSession
	return &rec, nil
}

// touchEdgePresence renews a session, or adds one the caller did not find.
func (s *Server) touchEdgePresence(app string, env DeployEnv, branch, id, slot string, now int64) {
	p := &s.edgePresence
	p.mu.Lock()
	defer p.mu.Unlock()
	row, ok := p.lookup(id)
	if !ok {
		row = edgePresenceRow{edgePresenceSession{ID: id, Slot: slot}, app, branch, env}
	} else if row.LastSeen > now {
		return
	}
	row.LastSeen = now + edgePresenceWriteLease.Milliseconds()
	p.remember(row)
	if p.dirty == nil {
		p.dirty = map[string]edgePresenceRow{}
	}
	p.dirty[id] = row
	if !p.scheduled {
		p.scheduled = true
		time.AfterFunc(edgePresenceFlushDelay, func() { _ = s.flushEdgePresence() })
	}
}

func (s *Server) flushEdgePresence() error {
	p := &s.edgePresence
	p.flushMu.Lock()
	defer p.flushMu.Unlock()
	p.mu.Lock()
	rows := p.dirty
	p.dirty, p.scheduled = nil, false
	// Still visible to lookups while they are being written.
	for _, row := range rows {
		p.remember(row)
	}
	prune := len(rows) > 0 && time.Since(p.pruned) > 10*time.Minute
	p.mu.Unlock()
	if len(rows) == 0 {
		return nil
	}
	err := s.writeEdgePresence(rows, prune)
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		p.failures = 0
		if prune {
			p.pruned = time.Now()
		}
		return nil
	}
	if p.failures++; p.failures > 5 {
		fmt.Fprintf(os.Stderr, "edge presence: dropped %d updates: %v\n", len(rows), err)
		return err
	}
	if p.dirty == nil {
		p.dirty = map[string]edgePresenceRow{}
	}
	for id, row := range rows {
		if _, newer := p.dirty[id]; !newer {
			p.dirty[id] = row
		}
	}
	if !p.scheduled {
		p.scheduled = true
		time.AfterFunc(time.Second, func() { _ = s.flushEdgePresence() })
	}
	return err
}

func (s *Server) writeEdgePresence(rows map[string]edgePresenceRow, prune bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO edge_presence(id,app,env,branch,slot,last_seen_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET last_seen_at=MAX(last_seen_at,excluded.last_seen_at)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(row.ID, row.App, string(row.Env), row.Branch, row.Slot, row.LastSeen); err != nil {
			return err
		}
	}
	if prune {
		if _, err := tx.Exec(`DELETE FROM edge_presence WHERE last_seen_at<?`, time.Now().Add(-edgePresenceKeep-edgePresenceTTL()).UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// forgetEdgePresence drops what is only in memory, for changes made in SQL.
func (s *Server) forgetEdgePresence() {
	s.edgePresence.mu.Lock()
	s.edgePresence.recent, s.edgePresence.older = nil, nil
	s.edgePresence.mu.Unlock()
}
