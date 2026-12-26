package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Each of these held one database connection while asking for another. With
// enough dashboards open at once, every request waited forever. One connection
// makes a nested query hang every time.
func TestDashboardReadsUseOneConnection(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	for _, query := range []string{
		`INSERT INTO project_services (project,name,type,branch,env,container) VALUES ('demo','db','postgres','main','prod','db-1')`,
		`INSERT INTO github_projects (app,connection_id,repo_full_name,clone_url,html_url,production_branch,webhook_id,webhook_secret_enc,status_context,created_at,updated_at) VALUES ('demo','','acme/demo','','','main',1,'','relay',1,1)`,
	} {
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	s.db.SetMaxOpenConns(1)
	viewer := &UserSession{UserID: "u1", Username: "viewer", Role: "viewer"}
	for name, read := range map[string]func() error{
		"snapshot": func() error { _, err := s.buildSnapshotJSONForSession(viewer); return err },
		"projects": func() error {
			w := httptest.NewRecorder()
			s.handleProjects(w, httptest.NewRequest(http.MethodGet, "/api/projects", nil))
			if w.Code != 200 {
				t.Errorf("projects: %d %s", w.Code, w.Body)
			}
			return nil
		},
		"github": func() error { _, err := s.listGitHubProjectViews(""); return err },
	} {
		done := make(chan error, 1)
		go func() { done <- read() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s waits for a second database connection", name)
		}
	}
}
