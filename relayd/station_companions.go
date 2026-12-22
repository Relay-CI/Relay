package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func migrateStationCredentials(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS station_database_credentials(
 volume TEXT PRIMARY KEY, credentials TEXT NOT NULL)`)
	return err
}

// Persist both passwords before starting the database. Only the restricted
// application credential is used in the connection URL. Keep credentials
// alongside retained volumes when a lane is stopped or a service is removed.
func (s *Server) stationDatabasePasswords(volume string) (string, string, error) {
	if !s.relaySecretKeyConfigured() {
		return "", "", fmt.Errorf("set RELAY_SECRET_KEY before provisioning Station databases")
	}
	var enc string
	err := s.db.QueryRow("SELECT credentials FROM station_database_credentials WHERE volume=?", volume).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		var random [48]byte
		if _, err = rand.Read(random[:]); err != nil {
			return "", "", err
		}
		enc = s.encryptSecret(hex.EncodeToString(random[:]))
		if !strings.HasPrefix(enc, "enc:") {
			return "", "", fmt.Errorf("cannot protect Station database credentials")
		}
		if _, err = s.db.Exec("INSERT OR IGNORE INTO station_database_credentials(volume,credentials) VALUES(?,?)", volume, enc); err != nil {
			return "", "", err
		}
		err = s.db.QueryRow("SELECT credentials FROM station_database_credentials WHERE volume=?", volume).Scan(&enc)
	}
	if err != nil {
		return "", "", err
	}
	raw := s.decryptSecret(enc)
	if _, err := hex.DecodeString(raw); err != nil || len(raw) != 96 || !strings.HasPrefix(enc, "enc:") {
		return "", "", fmt.Errorf("cannot decrypt retained database credentials")
	}
	return raw[:48], raw[48:], nil
}

// A database flushes and closes its files after SIGTERM. Being killed instead
// costs a crash recovery on the next start.
const stationDatabaseStopGrace = 30 * time.Second

func stationServiceID(app string, env DeployEnv, branch string, svc ServiceConfig) string {
	id := sha256.Sum256([]byte(app + "\x00" + string(env) + "\x00" + branch + "\x00" + svc.Name))
	return fmt.Sprintf("station-svc-%x", id[:16])
}

func (s *Server) stationServiceSpec(app string, env DeployEnv, branch string, svc ServiceConfig) (ContainerSpec, ProjectService, string, error) {
	var spec ContainerSpec
	var ps ProjectService
	invalid := func(reason string) (ContainerSpec, ProjectService, string, error) {
		return ContainerSpec{}, ProjectService{}, "", fmt.Errorf("Station companion %q: %s", svc.Name, reason)
	}
	if serviceHostAliasName(svc.Name) == "" || strings.ToLower(svc.Name) != svc.Name || strings.Contains(svc.Name, ".") || svc.Name == "localhost" || len(svc.Name) > 63 {
		return invalid("use a lowercase DNS label")
	}
	if svc.Profile != "" || svc.PoolerImage != "" || svc.HostPort != 0 || svc.Command != "" || svc.Health != nil || len(svc.Volumes) > 0 || len(svc.Env) > 0 {
		return invalid("only private service ports, managed storage and built-in readiness are supported")
	}
	port := serviceDefaultPort(svc.Type)
	if svc.Type == "custom" {
		port = svc.Port
	}
	if port < 1 || port > 65535 || svc.Port != 0 && svc.Port != port {
		return invalid("invalid or nonstandard port")
	}
	name := stationServiceID(app, env, branch, svc)
	network := appNetworkName(app, env, branch)
	key := strings.ToUpper(strings.ReplaceAll(svc.Name, "-", "_")) + "_URL"
	spec = ContainerSpec{Name: name, Network: network, RestartPolicy: "unless-stopped", NoNewPrivileges: true, PIDsLimit: 512, MemLimit: "1g", Env: []string{"PORT=" + strconv.Itoa(port)}}
	ps = ProjectService{Project: app, Name: svc.Name, Type: svc.Type, Env: string(env), Branch: branch, Container: name, Network: network, EnvKey: key, Port: port, SpecHash: serviceConfigHash(svc)}
	host := net.JoinHostPort(svc.Name, strconv.Itoa(port))
	if svc.Type == "custom" {
		if !strings.HasPrefix(svc.Image, stationSnapshotPrefix(app, env, branch)) || safe(svc.Image) != svc.Image || !runtimeArtifactExists(EngineStation, svc.Image) {
			return invalid("custom services require an existing snapshot of this lane")
		}
		spec.Image = svc.Image
		ps.Image = svc.Image
		spec.DropCapabilities = []string{"ALL"}
		return spec, ps, "http://" + host, nil
	}
	if svc.Image != "" || svc.Version != "" && safe(svc.Version) != svc.Version {
		return invalid("use an official database image and version tag")
	}
	target := map[string]string{"postgres": "/var/lib/postgresql/data", "mysql": "/var/lib/mysql", "redis": "/data", "mongo": "/data/db"}[svc.Type]
	if target == "" {
		return invalid("unsupported database type")
	}
	if svc.Type == "postgres" && svc.Version != "" {
		major, _ := strconv.Atoi(strings.SplitN(strings.SplitN(svc.Version, ".", 2)[0], "-", 2)[0])
		if major < 12 || major >= 18 {
			return invalid("Postgres data layout requires a 12 to 17 tag")
		}
	}
	ps.Volume = name + "-" + svc.Type + "-data"
	ps.Image = serviceImageName(svc)
	spec.Image = ps.Image
	spec.StopGrace = stationDatabaseStopGrace
	spec.Tmpfs = []string{"/tmp:mode=1777,size=128m"}
	spec.Volumes = []string{ps.Volume + ":" + target}
	admin, password, err := s.stationDatabasePasswords(ps.Volume)
	if err != nil {
		return invalid(err.Error())
	}
	u := url.URL{Scheme: svc.Type, User: url.UserPassword("relay", password), Host: host, Path: "/relay"}
	switch svc.Type {
	case "postgres":
		u.RawQuery = "sslmode=disable"
		spec.Env = append(spec.Env, "POSTGRES_PASSWORD="+admin, "POSTGRES_DB=relay", "RELAY_DB_PASSWORD="+password)
		spec.Command = []string{"/bin/sh", "-ec", `printf "CREATE ROLE relay LOGIN PASSWORD '%s'; ALTER DATABASE relay OWNER TO relay; GRANT ALL ON SCHEMA public TO relay;\n" "$RELAY_DB_PASSWORD" > /docker-entrypoint-initdb.d/relay.sql
 exec /usr/local/bin/docker-entrypoint.sh postgres`}
	case "mysql":
		spec.Env = append(spec.Env, "MYSQL_ROOT_PASSWORD="+admin, "MYSQL_DATABASE=relay", "MYSQL_USER=relay", "MYSQL_PASSWORD="+password)
	case "redis":
		u.User = url.UserPassword("", password)
		u.Path = "/0"
		spec.Env = append(spec.Env, "RELAY_DB_PASSWORD="+password)
		spec.Command = []string{"/bin/sh", "-ec", `umask 077
 printf 'requirepass %s\nappendonly yes\ndir /data\nbind 0.0.0.0\n' "$RELAY_DB_PASSWORD" >/tmp/relay-redis.conf
 chown redis /tmp/relay-redis.conf
 exec /usr/local/bin/docker-entrypoint.sh redis-server /tmp/relay-redis.conf`}
	case "mongo":
		u.Scheme = "mongodb"
		spec.Env = append(spec.Env, "MONGO_INITDB_ROOT_USERNAME=stationadmin", "MONGO_INITDB_ROOT_PASSWORD="+admin, "MONGO_INITDB_DATABASE=relay", "RELAY_DB_PASSWORD="+password)
		spec.Command = []string{"/bin/sh", "-ec", `echo 'db.createUser({user:"relay",pwd:process.env.RELAY_DB_PASSWORD,roles:[{role:"readWrite",db:"relay"}]})' >/docker-entrypoint-initdb.d/relay.js
 exec /usr/local/bin/docker-entrypoint.sh mongod --bind_ip_all --wiredTigerCacheSizeGB 0.25`}
	}
	return spec, ps, u.String(), nil
}

var stationServiceLocks sync.Map

func (s *Server) ensureStationService(app string, env DeployEnv, branch string, svc ServiceConfig, force bool) (string, string, error) {
	if s.stationRuntime == nil {
		return "", "", fmt.Errorf("Station runtime unavailable")
	}
	svc = normalizeServiceConfig(svc)
	lock, _ := stationServiceLocks.LoadOrStore(stationServiceID(app, env, branch, svc), &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	spec, ps, connection, err := s.stationServiceSpec(app, env, branch, normalizeServiceConfig(svc))
	if err != nil {
		return "", "", err
	}
	old, err := s.getProjectService(app, string(env), branch, svc.Name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	if old != nil && (old.Container != spec.Name || old.Volume != ps.Volume || old.Type != svc.Type) {
		return "", "", fmt.Errorf("companion belongs to another runtime or volume, explicit migration required")
	}
	a, err := getStationAgent()
	if err != nil || a == nil {
		return "", "", fmt.Errorf("Station daemon unavailable")
	}
	stats, err := a.Stats()
	if err != nil {
		return "", "", err
	}
	var id string
	for _, c := range stats.Containers {
		if c.App != spec.Name {
			continue
		}
		if id != "" || old == nil {
			return "", "", fmt.Errorf("unreconciled Station companion %s", svc.Name)
		}
		if old.SpecHash != ps.SpecHash {
			return "", "", fmt.Errorf("stop %s explicitly before changing its configuration", svc.Name)
		}
		id = c.ID
	}
	if force && id != "" {
		if !a.StopApp(spec.Name) {
			return "", "", fmt.Errorf("companion stop unconfirmed")
		}
		id = ""
	}
	if id == "" {
		if ps.Volume != "" {
			initialized, err := s.stationDatabaseInitialized(ps.Volume)
			if err != nil {
				return "", "", err
			}
			if err := guardStationVolume(initialized, svc.Name, ps.Volume, func(name string) (bool, error) { return a.volume("GET", name) }); err != nil {
				return "", "", err
			}
		}
		if err := s.saveProjectService(&ps); err != nil {
			return "", "", err
		}
		if err := s.stationRuntime.RunDetached(spec); err != nil {
			return "", "", err
		}
		rec, err := latestStationContainerByApp(spec.Name)
		if err != nil || rec == nil {
			return "", "", fmt.Errorf("missing companion record")
		}
		id = rec.ID
	}
	res, err := a.WaitReady(id, "", false, 90*time.Second)
	if err != nil {
		return "", "", err
	}
	if !res.Ready {
		return "", "", fmt.Errorf("companion %s not ready: %s", svc.Name, res.Error)
	}
	ip := s.stationRuntime.ContainerIP(spec.Name)
	if net.ParseIP(ip) == nil {
		return "", "", fmt.Errorf("missing private address for companion %s", svc.Name)
	}
	if svc.Type != "custom" {
		if err := verifyStationDatabase(a, spec, svc, ip, connection); err != nil {
			return "", "", err
		}
		if _, err := s.db.Exec(`UPDATE station_database_credentials SET initialized=1 WHERE volume=?`, ps.Volume); err != nil {
			return "", "", err
		}
	}
	return ps.EnvKey, connection, nil
}

func (s *Server) stationCompanions(app string, env DeployEnv, branch string, services []ServiceConfig, force bool) (companionOrchestrationResult, error) {
	result := companionOrchestrationResult{Environment: map[string]string{}, NetworkName: appNetworkName(app, env, branch), Desired: desiredCompanionMap(services)}
	for _, svc := range services {
		if !serviceShouldRun(svc) {
			continue
		}
		k, v, err := s.ensureStationService(app, env, branch, svc, force)
		if err != nil {
			return result, err
		}
		result.Environment[k] = v
	}
	return result, nil
}

func stationOwnsService(svc ProjectService) bool {
	return svc.Container == stationServiceID(svc.Project, DeployEnv(svc.Env), svc.Branch, ServiceConfig{Name: svc.Name})
}

func (s *Server) controlCompanion(log func(string, ...any), app string, env DeployEnv, branch string, svc ServiceConfig, force bool) (companionOrchestrationResult, error) {
	state, err := s.getAppState(app, env, branch)
	if err != nil {
		return companionOrchestrationResult{}, err
	}
	if firstNonEmptyEngine(state.Engine) == EngineStation {
		return s.stationCompanions(app, env, branch, []ServiceConfig{svc}, force)
	}
	return s.orchestrateCompanions(log, app, env, branch, []ServiceConfig{svc}, force, false, companionFailureFatal)
}

// A successful TCP connection is insufficient for a recovering database.
// Authenticate from a throwaway client on the same bridge as the application.
// Only pass the application credential to the probe, never the admin password.
func verifyStationDatabase(a *stationAgent, spec ContainerSpec, svc ServiceConfig, ip, connection string) (err error) {
	u, err := url.Parse(connection)
	if err != nil {
		return fmt.Errorf("invalid private service URL")
	}
	password, _ := u.User.Password()
	check := map[string]string{
		"postgres": `PGPASSWORD="$DB_PASSWORD" psql -U relay -h "$DB_HOST" -d relay -c 'SELECT 1'`,
		"mysql":    `MYSQL_PWD="$DB_PASSWORD" mysql -h "$DB_HOST" -urelay relay -e 'SELECT 1'`,
		"mongo":    `mongosh --quiet --norc "$DB_HOST/relay" --eval 'if (!db.auth("relay",process.env.DB_PASSWORD).ok) quit(1); db.getCollectionNames()'`,
		"redis":    `REDISCLI_AUTH="$DB_PASSWORD" redis-cli -h "$DB_HOST" PING | grep -q PONG`,
	}[svc.Type]
	if check == "" || password == "" {
		return fmt.Errorf("missing private database probe")
	}
	name := spec.Name + "-probe"
	if !a.StopApp(name) {
		return fmt.Errorf("cannot clean previous database probe")
	}
	defer func() {
		if !a.StopApp(name) && err == nil {
			err = fmt.Errorf("database probe cleanup failed")
		}
	}()
	client, err := a.RunContainer(agentRunContainerReq{App: name, Image: spec.Image, NetMode: "bridge", Network: spec.Network, ExtraHosts: []string{svc.Name + ":" + ip}, Memory: "512m", CPUs: "1", PidsLimit: 128, CapDrop: []string{"ALL"}, Env: []string{"DB_PASSWORD=" + password, "DB_HOST=" + svc.Name}, Command: []string{"/bin/sh", "-ec", "until " + check + "; do sleep 1; done"}})
	if err != nil {
		return fmt.Errorf("start database probe: %w", err)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		st, err := a.Stats()
		if err != nil {
			return err
		}
		for _, c := range st.Containers {
			if c.ID == client.ID && c.ExitCode != nil {
				if *c.ExitCode == 0 {
					return nil
				}
				return fmt.Errorf("database probe exited with code %d", *c.ExitCode)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("database %s not ready for authenticated connections", svc.Name)
}
