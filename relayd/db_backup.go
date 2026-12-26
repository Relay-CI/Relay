package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Database backups are pg_dump archives of RelayDB and postgres services. The
// commands run inside the database container, so client and server versions
// always match and no credential leaves it.

const (
	backupManual     = "manual"
	backupScheduled  = "scheduled"
	backupPreRestore = "pre-restore"

	backupTimeout       = 6 * time.Hour
	backupRetryInterval = time.Hour
)

type DatabaseBackup struct {
	ID            string `json:"id"`
	App           string `json:"app"`
	Env           string `json:"env"`
	Branch        string `json:"branch"`
	Service       string `json:"service"`
	Kind          string `json:"kind"`
	Status        string `json:"status"` // running, succeeded, failed
	Error         string `json:"error,omitempty"`
	SizeBytes     int64  `json:"size_bytes"`
	SHA256        string `json:"sha256,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	EndedAt       int64  `json:"ended_at,omitempty"`
	RestoreStatus string `json:"restore_status,omitempty"`
	RestoreError  string `json:"restore_error,omitempty"`
	RestoredAt    int64  `json:"restored_at,omitempty"`
}

func migrateDatabaseBackups(tx *sql.Tx) error {
	return execSQLiteStatements(tx, []string{
		`CREATE TABLE IF NOT EXISTS database_backups (
			id TEXT PRIMARY KEY, app TEXT NOT NULL, env TEXT NOT NULL, branch TEXT NOT NULL,
			service TEXT NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL,
			error TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
			sha256 TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL,
			ended_at INTEGER NOT NULL DEFAULT 0, restore_status TEXT NOT NULL DEFAULT '',
			restore_error TEXT NOT NULL DEFAULT '', restored_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX IF NOT EXISTS database_backups_service ON database_backups(app,env,branch,service,created_at)`,
	})
}

func envIntAtLeast(name string, minimum, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && n >= minimum {
		return n
	}
	return fallback
}

// backupInterval is zero when scheduled backups are off.
func backupInterval() time.Duration {
	return time.Duration(envIntAtLeast("RELAY_BACKUP_INTERVAL_HOURS", 0, 24)) * time.Hour
}

func backupKeep() int { return envIntAtLeast("RELAY_BACKUP_KEEP", 1, 7) }

func (s *Server) backupDir() string {
	if dir := strings.TrimSpace(os.Getenv("RELAY_BACKUP_DIR")); dir != "" {
		return dir
	}
	return filepath.Join(s.dataDir, "backups")
}

// IDs are random hex, so the path cannot leave the backup directory.
func (s *Server) backupPath(id string) string { return filepath.Join(s.backupDir(), id+".dump") }

func execInDatabase(ctx context.Context, container, script string, stdin io.Reader, stdout io.Writer) error {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, container, "sh", "-c", script)...)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		message := strings.TrimSpace(stderr.String())
		if len(message) > 2000 {
			message = message[len(message)-2000:]
		}
		return fmt.Errorf("%w: %s", err, message)
	}
	return nil
}

const (
	dumpScript   = `exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" --format=custom`
	verifyScript = `exec pg_restore --list`

	// The archive is loaded into a new database. The live one is replaced only
	// after that succeeded, so a failed restore changes nothing.
	loadScript = `set -e
psql -Xq -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d template1 -c 'DROP DATABASE IF EXISTS relay_restore_new' -c 'CREATE DATABASE relay_restore_new TEMPLATE template0' >&2
exec pg_restore -U "$POSTGRES_USER" -d relay_restore_new --exit-on-error`

	discardLoadScript = `exec psql -Xq -U "$POSTGRES_USER" -d template1 -c 'DROP DATABASE IF EXISTS relay_restore_new'`

	swapScript = `sql() { psql -Xq -v ON_ERROR_STOP=1 -v live="$POSTGRES_DB" -U "$POSTGRES_USER" -d template1; }
if sql <<'SQL'
DROP DATABASE IF EXISTS relay_restore_old;
ALTER DATABASE :"live" ALLOW_CONNECTIONS false;
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = :'live' \g /dev/null
BEGIN;
ALTER DATABASE :"live" RENAME TO relay_restore_old;
ALTER DATABASE relay_restore_new RENAME TO :"live";
COMMIT;
SQL
then
  echo 'DROP DATABASE IF EXISTS relay_restore_old;' | sql || true
else
  echo 'ALTER DATABASE :"live" ALLOW_CONNECTIONS true;' | sql
  exit 1
fi`
)

var errBackupBusy = errors.New("a backup or restore of this database is already running")

// claimDatabase keeps backups and restores of one database apart.
func (s *Server) claimDatabase(svc *ProjectService) (release func(), err error) {
	if _, busy := s.databaseJobs.LoadOrStore(svc.Container, true); busy {
		return nil, errBackupBusy
	}
	return func() { s.databaseJobs.Delete(svc.Container) }, nil
}

func (s *Server) backupService(app, env, branch, name string) (*ProjectService, error) {
	svc, err := s.getProjectService(app, env, branch, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no running database named %q in this lane", name)
	}
	if err != nil {
		return nil, err
	}
	if svc.Type != serviceTypeRelayDB && svc.Type != "postgres" {
		return nil, fmt.Errorf("backups support relaydb and postgres services, not %s", svc.Type)
	}
	if stationOwnsService(*svc) {
		return nil, fmt.Errorf("backups are not available for databases on the Station engine")
	}
	if !s.runtime.IsRunning(svc.Container) {
		return nil, fmt.Errorf("database %s is not running", name)
	}
	return svc, nil
}

func (s *Server) insertBackup(svc *ProjectService, kind string) (*DatabaseBackup, error) {
	b := &DatabaseBackup{ID: newID(), App: svc.Project, Env: svc.Env, Branch: svc.Branch, Service: svc.Name,
		Kind: kind, Status: "running", CreatedAt: time.Now().UnixMilli()}
	_, err := s.db.Exec(`INSERT INTO database_backups (id,app,env,branch,service,kind,status,created_at) VALUES (?,?,?,?,?,?,?,?)`,
		b.ID, b.App, b.Env, b.Branch, b.Service, b.Kind, b.Status, b.CreatedAt)
	return b, err
}

// runBackup needs the claim on the database.
func (s *Server) runBackup(svc *ProjectService, b *DatabaseBackup) error {
	err := s.writeBackup(svc, b)
	b.EndedAt, b.Status = time.Now().UnixMilli(), "succeeded"
	if err != nil {
		b.Status, b.Error = "failed", err.Error()
	}
	if _, dbErr := s.db.Exec(`UPDATE database_backups SET status=?, error=?, size_bytes=?, sha256=?, ended_at=? WHERE id=?`,
		b.Status, b.Error, b.SizeBytes, b.SHA256, b.EndedAt, b.ID); err == nil && dbErr != nil {
		err = dbErr
	}
	s.auditLog("system", "database.backup", b.App, fmt.Sprintf("service=%s env=%s branch=%s kind=%s status=%s", b.Service, b.Env, b.Branch, b.Kind, b.Status))
	if err != nil {
		fmt.Fprintf(os.Stderr, "backup %s/%s/%s/%s: %v\n", b.App, b.Env, b.Branch, b.Service, err)
		if st, _ := s.getAppState(b.App, DeployEnv(b.Env), b.Branch); st != nil {
			s.notifyLane(st, "backup.failed", fmt.Sprintf("Backup of database %s failed: %s (%s, %s)\n%v", b.Service, b.App, b.Env, b.Branch, err), map[string]any{"backup": b})
		}
		return err
	}
	s.pruneBackups(b)
	return nil
}

func (s *Server) writeBackup(svc *ProjectService, b *DatabaseBackup) error {
	if err := os.MkdirAll(s.backupDir(), 0700); err != nil {
		return err
	}
	var last int64
	_ = s.db.QueryRow(`SELECT size_bytes FROM database_backups WHERE app=? AND env=? AND branch=? AND service=? AND status='succeeded' ORDER BY created_at DESC LIMIT 1`,
		b.App, b.Env, b.Branch, b.Service).Scan(&last)
	need := max(512, int(2*last>>20))
	if free := diskAvailableMB(s.backupDir()); free > 0 && free < need {
		return fmt.Errorf("not enough disk space for a backup: %d MB free, %d MB needed", free, need)
	}
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	tmp, err := os.CreateTemp(s.backupDir(), "partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	hash := sha256.New()
	if err := execInDatabase(ctx, svc.Container, dumpScript, nil, io.MultiWriter(tmp, hash)); err != nil {
		return fmt.Errorf("pg_dump: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := execInDatabase(ctx, svc.Container, verifyScript, tmp, io.Discard); err != nil {
		return fmt.Errorf("the archive is not readable: %w", err)
	}
	info, err := tmp.Stat()
	if err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	b.SizeBytes, b.SHA256 = info.Size(), hex.EncodeToString(hash.Sum(nil))
	return os.Rename(tmp.Name(), s.backupPath(b.ID))
}

// pruneBackups keeps the newest backups of each kind, so scheduled ones never
// push out a manual one.
func (s *Server) pruneBackups(b *DatabaseBackup) {
	for _, status := range []string{"succeeded", "failed"} {
		rows, err := s.db.Query(`SELECT id FROM database_backups WHERE app=? AND env=? AND branch=? AND service=? AND kind=? AND status=?
			AND restore_status<>'running' ORDER BY created_at DESC, rowid DESC LIMIT -1 OFFSET ?`, b.App, b.Env, b.Branch, b.Service, b.Kind, status, backupKeep())
		if err != nil {
			return
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		for _, id := range ids {
			if err := s.deleteBackup(id); err != nil {
				fmt.Fprintf(os.Stderr, "remove old backup %s: %v\n", id, err)
			}
		}
	}
}

func (s *Server) deleteBackup(id string) error {
	if err := os.Remove(s.backupPath(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM database_backups WHERE id=?`, id)
	return err
}

func (s *Server) openVerifiedBackup(b *DatabaseBackup) (*os.File, error) {
	file, err := os.Open(s.backupPath(b.ID))
	if err != nil {
		return nil, fmt.Errorf("open backup: %w", err)
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, file); err == nil && hex.EncodeToString(hash.Sum(nil)) != b.SHA256 {
		err = errors.New("the backup file is damaged: its checksum does not match")
	}
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// restoreBackup needs the claims on the lane and the database.
func (s *Server) restoreBackup(svc *ProjectService, b *DatabaseBackup) error {
	file, err := s.openVerifiedBackup(b)
	if err != nil {
		return err
	}
	defer file.Close()
	safety, err := s.insertBackup(svc, backupPreRestore)
	if err != nil {
		return err
	}
	if err := s.runBackup(svc, safety); err != nil {
		return fmt.Errorf("the current data could not be saved first, nothing was changed: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	if err := execInDatabase(ctx, svc.Container, loadScript, file, io.Discard); err != nil {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		_ = execInDatabase(cleanup, svc.Container, discardLoadScript, nil, io.Discard)
		return fmt.Errorf("the backup could not be loaded, the database was not changed: %w", err)
	}
	if err := execInDatabase(ctx, svc.Container, swapScript, nil, io.Discard); err != nil {
		return fmt.Errorf("switch to the restored database: %w", err)
	}
	return nil
}

func (s *Server) setRestoreStatus(id, status string, err error) error {
	message := ""
	if err != nil {
		message = err.Error()
	}
	_, dbErr := s.db.Exec(`UPDATE database_backups SET restore_status=?, restore_error=?, restored_at=? WHERE id=?`, status, message, time.Now().UnixMilli(), id)
	return dbErr
}

const backupColumns = `id,app,env,branch,service,kind,status,error,size_bytes,sha256,created_at,ended_at,restore_status,restore_error,restored_at`

func scanBackup(row interface{ Scan(...any) error }) (*DatabaseBackup, error) {
	var b DatabaseBackup
	err := row.Scan(&b.ID, &b.App, &b.Env, &b.Branch, &b.Service, &b.Kind, &b.Status, &b.Error, &b.SizeBytes, &b.SHA256,
		&b.CreatedAt, &b.EndedAt, &b.RestoreStatus, &b.RestoreError, &b.RestoredAt)
	return &b, err
}

// recoverBackups settles work that a relayd restart interrupted.
func (s *Server) recoverBackups() {
	_, _ = s.db.Exec(`UPDATE database_backups SET status='failed', error='relayd restarted during the backup' WHERE status='running'`)
	_, _ = s.db.Exec(`UPDATE database_backups SET restore_status='failed', restore_error='relayd restarted during the restore; check the data, and restore again if needed' WHERE restore_status='running'`)
	partial, _ := filepath.Glob(filepath.Join(s.backupDir(), "partial-*"))
	for _, path := range partial {
		_ = os.Remove(path)
	}
}

func (s *Server) runBackupWorker() {
	if backupInterval() == 0 {
		return
	}
	time.Sleep(5 * time.Minute)
	for {
		s.runDueBackups(time.Now())
		time.Sleep(10 * time.Minute)
	}
}

// runDueBackups works through the databases one at a time to limit the load.
func (s *Server) runDueBackups(now time.Time) {
	rows, err := s.db.Query(`SELECT project, env, branch, name FROM project_services WHERE type IN ('relaydb','postgres')`)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backups: %v\n", err)
		return
	}
	var due [][4]string
	for rows.Next() {
		var k [4]string
		if rows.Scan(&k[0], &k[1], &k[2], &k[3]) == nil {
			due = append(due, k)
		}
	}
	_ = rows.Close()
	for _, k := range due {
		var succeeded, attempted int64
		_ = s.db.QueryRow(`SELECT COALESCE(MAX(CASE WHEN status='succeeded' THEN created_at END),0), COALESCE(MAX(created_at),0)
			FROM database_backups WHERE app=? AND env=? AND branch=? AND service=? AND kind='scheduled'`, k[0], k[1], k[2], k[3]).Scan(&succeeded, &attempted)
		if now.Sub(time.UnixMilli(succeeded)) < backupInterval() || now.Sub(time.UnixMilli(attempted)) < backupRetryInterval {
			continue
		}
		svc, err := s.backupService(k[0], k[1], k[2], k[3])
		if err != nil {
			continue // stopped, or on Station
		}
		release, err := s.claimDatabase(svc)
		if err != nil {
			continue
		}
		func() {
			defer release()
			if b, err := s.insertBackup(svc, backupScheduled); err == nil {
				_ = s.runBackup(svc, b)
			}
		}()
	}
}

func (s *Server) backupCheck() (doctorCheck, bool) {
	var failed int
	var detail string
	err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(b.app||'/'||b.env||'/'||b.branch||'/'||b.service||': '||b.error),'')
		FROM database_backups b JOIN project_services p ON p.project=b.app AND p.env=b.env AND p.branch=b.branch AND p.name=b.service
		WHERE b.status='failed' AND b.created_at=(SELECT MAX(created_at) FROM database_backups x
			WHERE x.app=b.app AND x.env=b.env AND x.branch=b.branch AND x.service=b.service AND x.status<>'running')`).Scan(&failed, &detail)
	if err != nil {
		return doctorError("Database backups could not be checked", err.Error(), ""), true
	}
	if failed > 0 {
		return doctorError(fmt.Sprintf("The last backup of %d database(s) failed", failed), detail, "Fix the cause, then run relay db backup."), true
	}
	var databases int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM project_services WHERE type IN ('relaydb','postgres')`).Scan(&databases)
	if databases == 0 {
		return doctorCheck{}, false
	}
	if backupInterval() == 0 {
		return doctorWarn("Scheduled database backups are off", "RELAY_BACKUP_INTERVAL_HOURS is 0.", "Remove the setting to back up once a day."), true
	}
	return doctorOK("Database backups are scheduled", s.backupDir()), true
}

// handleBackups lists, creates and deletes backups.
func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		app, env, branch := q.Get("app"), normalizeDeployEnv(q.Get("env")), q.Get("branch")
		if !validDeployTarget(app, env, branch) {
			httpError(w, 400, "app, env, and branch required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, app, env, "viewer"); !ok {
			return
		}
		rows, err := s.db.Query(`SELECT `+backupColumns+` FROM database_backups WHERE app=? AND env=? AND branch=? ORDER BY created_at DESC`, app, string(env), branch)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		defer rows.Close()
		out := []*DatabaseBackup{}
		for rows.Next() {
			b, err := scanBackup(rows)
			if err != nil {
				httpError(w, 500, err.Error())
				return
			}
			out = append(out, b)
		}
		writeJSON(w, 200, out)
	case http.MethodPost:
		var body struct {
			App    string    `json:"app"`
			Env    DeployEnv `json:"env"`
			Branch string    `json:"branch"`
			Name   string    `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		body.Env = normalizeDeployEnv(string(body.Env))
		if !validDeployTarget(body.App, body.Env, body.Branch) || body.Name == "" {
			httpError(w, 400, "app, env, branch, and name required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, body.App, body.Env, "deployer"); !ok {
			return
		}
		svc, err := s.backupService(body.App, string(body.Env), body.Branch, body.Name)
		if err != nil {
			httpError(w, 409, err.Error())
			return
		}
		release, err := s.claimDatabase(svc)
		if err != nil {
			httpError(w, 409, err.Error())
			return
		}
		b, err := s.insertBackup(svc, backupManual)
		if err != nil {
			release()
			httpError(w, 500, err.Error())
			return
		}
		response := *b
		go runGuarded("database-backup", func() {
			defer release()
			_ = s.runBackup(svc, b)
		})
		writeJSON(w, http.StatusAccepted, response)
	case http.MethodDelete:
		b, ok := s.requestedBackup(w, r, r.URL.Query().Get("id"))
		if !ok {
			return
		}
		if b.Status == "running" || b.RestoreStatus == "running" {
			httpError(w, 409, errBackupBusy.Error())
			return
		}
		if err := s.deleteBackup(b.ID); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		s.auditLog(requestActorLabel(s, r), "database.backup_delete", b.App, "id="+b.ID)
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		httpError(w, 405, "method not allowed")
	}
}

// requestedBackup loads a backup the caller may use. Archives hold all data of
// the database, so reading one takes the same role as reading secrets.
func (s *Server) requestedBackup(w http.ResponseWriter, r *http.Request, id string) (*DatabaseBackup, bool) {
	b, err := scanBackup(s.db.QueryRow(`SELECT `+backupColumns+` FROM database_backups WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		httpError(w, 404, "backup not found")
		return nil, false
	}
	if err != nil {
		httpError(w, 500, err.Error())
		return nil, false
	}
	if _, ok := s.requireLaneAccess(w, r, b.App, DeployEnv(b.Env), "deployer"); !ok {
		return nil, false
	}
	return b, true
}

func (s *Server) handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	b, ok := s.requestedBackup(w, r, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	if b.Status != "succeeded" {
		httpError(w, 409, "this backup did not complete")
		return
	}
	file, err := os.Open(s.backupPath(b.ID))
	if err != nil {
		httpError(w, 500, "open backup: "+err.Error())
		return
	}
	defer file.Close()
	s.auditLog(requestActorLabel(s, r), "database.backup_download", b.App, "id="+b.ID)
	name := fmt.Sprintf("%s-%s-%s-%s.dump", safe(b.App), safe(b.Env), safe(b.Service), time.UnixMilli(b.CreatedAt).UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Relay-SHA256", b.SHA256)
	http.ServeContent(w, r, "", time.UnixMilli(b.CreatedAt), file)
}

func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var body struct {
		ID      string `json:"id"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	b, ok := s.requestedBackup(w, r, body.ID)
	if !ok {
		return
	}
	if body.Confirm != "RESTORE" {
		httpError(w, 400, "confirm must be RESTORE")
		return
	}
	if b.Status != "succeeded" {
		httpError(w, 409, "this backup did not complete")
		return
	}
	svc, err := s.backupService(b.App, b.Env, b.Branch, b.Service)
	if err != nil {
		httpError(w, 409, err.Error())
		return
	}
	// A deploy could replace the database container halfway.
	releaseLane, ok := s.claimLane(b.App, DeployEnv(b.Env), b.Branch)
	if !ok {
		httpError(w, 409, "another operation is running on this lane")
		return
	}
	releaseDatabase, err := s.claimDatabase(svc)
	if err == nil {
		if err = s.setRestoreStatus(b.ID, "running", nil); err != nil {
			releaseDatabase()
		}
	}
	if err != nil {
		releaseLane()
		httpError(w, 409, err.Error())
		return
	}
	actor := requestActorLabel(s, r)
	go runGuarded("database-restore", func() {
		defer releaseLane()
		defer releaseDatabase()
		err := s.restoreBackup(svc, b)
		status := "succeeded"
		if err != nil {
			status = "failed"
			fmt.Fprintf(os.Stderr, "restore %s: %v\n", b.ID, err)
		}
		_ = s.setRestoreStatus(b.ID, status, err)
		s.auditLog(actor, "database.restore", b.App, fmt.Sprintf("id=%s service=%s env=%s branch=%s status=%s", b.ID, b.Service, b.Env, b.Branch, status))
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"id": b.ID, "restore_status": "running"})
}
