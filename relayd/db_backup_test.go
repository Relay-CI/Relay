package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func addBackupService(t *testing.T, s *Server, kind string) *ProjectService {
	t.Helper()
	svc := &ProjectService{Project: "demo", Env: "prod", Branch: "main", Name: "db", Type: kind, Container: "demo-db"}
	if err := s.saveProjectService(svc); err != nil {
		t.Fatal(err)
	}
	s.runtime.(*mockRuntime).running["demo-db"] = true
	return svc
}

func TestBackupRetentionKeepsEachKind(t *testing.T) {
	t.Setenv("RELAY_BACKUP_KEEP", "2")
	s := newPreviewPortTestServer(t)
	svc := addBackupService(t, s, "postgres")
	if err := os.MkdirAll(s.backupDir(), 0700); err != nil {
		t.Fatal(err)
	}
	add := func(kind string) *DatabaseBackup {
		b, err := s.insertBackup(svc, kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.backupPath(b.ID), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE database_backups SET status='succeeded' WHERE id=?`, b.ID); err != nil {
			t.Fatal(err)
		}
		return b
	}
	manual := add(backupManual)
	oldest := add(backupScheduled)
	add(backupScheduled)
	s.pruneBackups(add(backupScheduled))
	if _, err := os.Stat(s.backupPath(oldest.ID)); !os.IsNotExist(err) {
		t.Fatal("the oldest scheduled backup was kept")
	}
	if _, err := os.Stat(s.backupPath(manual.ID)); err != nil {
		t.Fatal("a scheduled backup pushed out a manual one")
	}
}

func TestBackupRefusals(t *testing.T) {
	s := newPreviewPortTestServer(t)
	addBackupService(t, s, "redis")
	if _, err := s.backupService("demo", "prod", "main", "db"); err == nil || !strings.Contains(err.Error(), "redis") {
		t.Fatalf("got %v", err)
	}
	svc := addBackupService(t, s, "postgres")
	release, err := s.claimDatabase(svc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.claimDatabase(svc); err != errBackupBusy {
		t.Fatalf("got %v", err)
	}
	release()

	b, _ := s.insertBackup(svc, backupManual)
	restore := func(confirm string) int {
		rec := httptest.NewRecorder()
		s.handleBackupRestore(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"id":"`+b.ID+`","confirm":"`+confirm+`"}`)))
		return rec.Code
	}
	if code := restore(""); code != 400 {
		t.Fatalf("restored without confirmation: %d", code)
	}
	if code := restore("RESTORE"); code != 409 {
		t.Fatalf("restored an unfinished backup: %d", code)
	}
	s.recoverBackups()
	got, _ := scanBackup(s.db.QueryRow(`SELECT `+backupColumns+` FROM database_backups WHERE id=?`, b.ID))
	if got.Status != "failed" {
		t.Fatalf("interrupted backup is %s", got.Status)
	}
	if check, ok := s.backupCheck(); !ok || check.Status != "error" {
		t.Fatalf("doctor reports %+v", check)
	}

	// Archives hold every row, so a viewer must not download one.
	viewer := createUserSessionForTest(t, s, "viewer-user", "viewer")
	req := httptest.NewRequest(http.MethodGet, "/?id="+b.ID, nil)
	req.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: viewer})
	rec := httptest.NewRecorder()
	s.handleBackupDownload(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer download: %d", rec.Code)
	}
}

// Set RELAY_TEST_DOCKER=1 to run against real PostgreSQL containers.
func TestDockerBackupAndRestore(t *testing.T) {
	if os.Getenv("RELAY_TEST_DOCKER") != "1" {
		t.Skip("RELAY_TEST_DOCKER is not 1")
	}
	s := newPreviewPortTestServer(t)
	rt := &DockerRuntime{}
	s.runtime = rt
	key, err := loadOrCreateRelayDBKey(s.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	s.relayDB = newRelayDBManager(s.db, key, func() int { return 1024 })
	app := "backuptest-" + newID()[:8]
	network := companionNetworkName(app, EnvProd, "main")
	if err := rt.EnsureNetwork(network); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// By name: a failed start saves no service.
		name := "relay__" + app + "__prod__main__svc__db"
		rt.Remove(relayDBPoolContainerName(name))
		rt.Remove(name)
		rt.RemoveVolume(name + "_data")
		rt.RemoveNetwork(network)
	})
	_, url, err := s.startProjectService(t.Logf, app, "prod", "main", ServiceConfig{Name: "db", Type: "relaydb", Image: "postgres:17-alpine"}, network, false)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := s.backupService(app, "prod", "main", "db")
	if err != nil {
		t.Fatal(err)
	}
	pool := relayDBPoolContainerName(svc.Container)
	// Queries take the path an app takes: through the pooler.
	query := func(sql string) string {
		t.Helper()
		var out []byte
		var err error
		for range 20 {
			if out, err = rt.Exec(svc.Container, []string{"psql", "-XAtq", url, "-c", sql}); err == nil {
				return strings.TrimSpace(string(out))
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("%s: %v %s", sql, err, out)
		return ""
	}
	query(`CREATE ROLE reader; CREATE TABLE items(id serial PRIMARY KEY, name text); GRANT SELECT ON items TO reader; INSERT INTO items(name) SELECT 'näme '||g FROM generate_series(1,5000) g`)

	wait := func(id string) *DatabaseBackup {
		t.Helper()
		for range 240 {
			b, err := scanBackup(s.db.QueryRow(`SELECT `+backupColumns+` FROM database_backups WHERE id=?`, id))
			if err != nil {
				t.Fatal(err)
			}
			if b.Status != "running" && b.RestoreStatus != "running" {
				return b
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatal("timed out")
		return nil
	}
	rec := httptest.NewRecorder()
	s.handleBackups(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"app":"`+app+`","env":"prod","branch":"main","name":"db"}`)))
	var b DatabaseBackup
	if err := json.NewDecoder(rec.Body).Decode(&b); err != nil || rec.Code != http.StatusAccepted {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if got := wait(b.ID); got.Status != "succeeded" || got.SizeBytes < 1000 {
		t.Fatalf("backup: %+v", got)
	}
	rec = httptest.NewRecorder()
	s.handleBackupDownload(rec, httptest.NewRequest(http.MethodGet, "/?id="+b.ID, nil))
	if !strings.HasPrefix(rec.Body.String(), "PGDMP") {
		t.Fatalf("download: %d", rec.Code)
	}

	query(`DELETE FROM items WHERE id>10; CREATE TABLE added_later(x int)`)
	restore := func() *DatabaseBackup {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleBackupRestore(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"id":"`+b.ID+`","confirm":"RESTORE"}`)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("restore: %d %s", rec.Code, rec.Body)
		}
		if _, ok := s.claimLane(app, EnvProd, "main"); ok {
			t.Fatal("a deploy could start during the restore")
		}
		return wait(b.ID)
	}
	// Keep connections busy, as a live app would.
	stop := make(chan struct{})
	busy := make(chan struct{})
	go func() {
		defer close(busy)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = rt.Exec(svc.Container, []string{"psql", "-XAtq", url, "-c", "SELECT count(*), pg_sleep(0.2) FROM items"})
			}
		}
	}()
	got := restore()
	close(stop)
	<-busy
	if got.RestoreStatus != "succeeded" {
		t.Fatalf("restore: %+v", got)
	}
	const state = `SELECT count(*), max(name) FILTER (WHERE id=5000), to_regclass('added_later') IS NULL, has_table_privilege('reader','items','SELECT') FROM items`
	if got := query(state); got != "5000|näme 5000|t|t" {
		t.Fatalf("restored data: %s", got)
	}
	if got := query(`SELECT count(*) FROM pg_database WHERE datname LIKE 'relay_restore%'`); got != "0" {
		t.Fatalf("%s temporary databases left", got)
	}
	if !rt.IsRunning(pool) {
		t.Fatal("the pooler stopped")
	}
	query(`INSERT INTO items(name) VALUES('after')`)

	// The state before the restore was saved, and a bad archive changes nothing.
	var safety int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM database_backups WHERE kind='pre-restore' AND status='succeeded'`).Scan(&safety)
	if safety != 1 {
		t.Fatalf("%d safety backups", safety)
	}
	query(`ALTER TABLE items RENAME TO renamed; DROP OWNED BY reader; DROP ROLE reader`)
	if got := restore(); got.RestoreStatus != "failed" || !strings.Contains(got.RestoreError, "not changed") {
		t.Fatalf("a restore that needs a missing role: %+v", got)
	}
	if got := query(`SELECT count(*) FROM renamed`); got != "5001" {
		t.Fatalf("a failed restore changed the data: %s", got)
	}
	if err := os.WriteFile(s.backupPath(b.ID), []byte("PGDMP damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := restore(); got.RestoreStatus != "failed" || !strings.Contains(got.RestoreError, "checksum") {
		t.Fatalf("a damaged archive: %+v", got)
	}
	s.runDueBackups(time.Now())
	var scheduled int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM database_backups WHERE kind='scheduled' AND status='succeeded'`).Scan(&scheduled)
	s.runDueBackups(time.Now())
	var again int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM database_backups WHERE kind='scheduled'`).Scan(&again)
	if scheduled != 1 || again != 1 {
		t.Fatalf("scheduled backups: %d then %d", scheduled, again)
	}
}
