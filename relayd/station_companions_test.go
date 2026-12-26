package main

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStationServicePasswords(t *testing.T) {
	s := newPreviewPortTestServer(t)
	svc := ServiceConfig{Name: "data", Type: "postgres"}
	if _, _, _, err := s.stationServiceSpec("test", EnvProd, "main", svc); err == nil {
		t.Fatal("missing encryption key accepted")
	}
	s.setRelaySecretKey("disposable-key", "test")
	for _, kind := range []string{"postgres", "redis", "mongo", "mysql"} {
		svc.Type = kind
		spec, ps, conn, err := s.stationServiceSpec("test", EnvProd, "main", svc)
		if err != nil {
			t.Fatal(err)
		}
		_, _, retry, err := s.stationServiceSpec("test", EnvProd, "main", svc)
		if err != nil || retry != conn || len(spec.PortBindings) != 0 || ps.EnvVal != "" || len(spec.Volumes) != 1 || spec.Network == "" {
			t.Fatal("unsafe or unstable companion")
		}
		u, _ := url.Parse(conn)
		pass, _ := u.User.Password()
		var actual string
		if err = s.db.QueryRow("SELECT credentials FROM station_database_credentials WHERE volume=?", ps.Volume).Scan(&actual); err != nil || len(pass) != 48 || strings.Contains(actual, pass) {
			t.Fatal("credential protection failed")
		}
	}
	if ok, err := hasEncryptedSecretRows(s.db); !ok || err != nil {
		t.Fatal("rotation would lose credentials")
	}
	for _, bad := range []ServiceConfig{{Name: "db", Type: "postgres", Version: "..."}, {Name: "db", Type: "mysql", HostPort: 3306}, {Name: "db", Type: "redis", Volumes: []string{"/:/data"}}, {Name: "db", Type: "mongo", Command: "test"}} {
		if _, _, _, err := s.stationServiceSpec("test", EnvProd, "main", bad); err == nil {
			t.Fatal("unsafe config allowed")
		}
	}
}

func TestStationPrivateCompanions(t *testing.T) {
	if os.Getenv("RELAY_TEST_STATION_DB") != "1" || !strings.HasPrefix(os.Getenv("STATION_CGROUP_PARENT"), "station-bench-") || os.Getenv("STATION_STATE_DIR") == "" || os.Getenv("STATION_SOCKET") == "" {
		t.Skip("requires disposable private daemon")
	}
	s := newPreviewPortTestServer(t)
	s.stationRuntime = newStationRuntime(t.TempDir())
	var key [32]byte
	rand.Read(key[:])
	s.setRelaySecretKey(hex.EncodeToString(key[:]), "test")
	a, err := getStationAgent()
	if a == nil || err != nil {
		t.Fatal("no daemon")
	}
	app := "test-" + hex.EncodeToString(key[:5])
	for _, kind := range []string{"redis", "postgres", "mysql", "mongo"} {
		t.Run(kind, func(t *testing.T) {
			svc := ServiceConfig{Name: kind, Type: kind, Version: map[string]string{"mysql": "8.4", "postgres": "16-alpine"}[kind]}
			name := stationServiceID(app, EnvProd, "main", svc)
			t.Cleanup(func() {
				if !a.StopApp(name) {
					t.Error("stop failed")
				}
			})
			_, first, err := s.ensureStationService(app, EnvProd, "main", svc, false)
			if err != nil {
				t.Fatal(err)
			}
			before, err := latestStationContainerByApp(name)
			if err != nil || before == nil {
				t.Fatal("no service")
			}
			time.Sleep(time.Second)
			_, second, err := s.ensureStationService(app, EnvProd, "main", svc, false)
			if err != nil || first != second {
				t.Fatal("reuse failed", err)
			}
			after, err := latestStationContainerByApp(name)
			if err != nil || after == nil || before.ID != after.ID || before.PID != after.PID {
				t.Fatal("unexpected service restart")
			}
			aliases := s.serviceHostAliasesForRuntime(s.stationRuntime, app, EnvProd, "main")
			if len(aliases) != 1 || aliases[0] != kind+":"+after.IP {
				t.Fatal("missing private alias")
			}
			u, err := url.Parse(first)
			if err != nil {
				t.Fatal("invalid URL")
			}
			pass, _ := u.User.Password()
			for step, command := range mapOfStationQueries[kind] {
				if step == 1 {
					_, restarted, err := s.ensureStationService(app, EnvProd, "main", svc, true)
					if err != nil || restarted != first {
						t.Fatal("restart lost credentials", err)
					}
				}
				client := name + "-client"
				check, err := a.RunContainer(agentRunContainerReq{App: client, Image: serviceImageName(svc), NetMode: "bridge", Network: appNetworkName(app, EnvProd, "main"), ExtraHosts: aliases,
					Memory: "512m", PidsLimit: 128, CPUs: "1", Env: []string{"TEST_AUTH=" + pass},
					Command: []string{"/bin/sh", "-ec", command + " && echo query-confirmed"}})
				if err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(25 * time.Second)
				for {
					data, _ := os.ReadFile(stationContainerLogPath(check.ID))
					if strings.Contains(string(data), "query-confirmed") {
						break
					}
					if time.Now().After(deadline) {
						a.StopApp(client)
						t.Fatalf("private authenticated query failed at step %d", step)
					}
					time.Sleep(100 * time.Millisecond)
				}
				if !a.StopApp(client) {
					t.Fatal("failed to stop test client")
				}
			}

		})
	}
}

var mapOfStationQueries = map[string][]string{
	"redis":    {`REDISCLI_AUTH="$TEST_AUTH" redis-cli -h redis SET relaytest 7319 | grep -q OK`, `REDISCLI_AUTH="$TEST_AUTH" redis-cli -h redis GET relaytest | grep -q 7319`},
	"mysql":    {`MYSQL_PWD="$TEST_AUTH" mysql -h mysql -urelay relay -e 'CREATE TABLE k(n int); INSERT INTO k VALUES(7319)'`, `MYSQL_PWD="$TEST_AUTH" mysql -h mysql -urelay relay -e 'SELECT n FROM k' | grep -q 7319`},
	"postgres": {`PGPASSWORD="$TEST_AUTH" psql -U relay -h postgres -d relay -v ON_ERROR_STOP=1 -c 'CREATE TABLE k(n int); INSERT INTO k VALUES(7319)'`, `PGPASSWORD="$TEST_AUTH" psql -U relay -h postgres -d relay -c 'SELECT n FROM k' | grep -q 7319`},
	"mongo":    {`mongosh --quiet --norc mongo/relay --eval 'db.auth("relay",process.env.TEST_AUTH); db.k.insertOne({n:7319})'`, `mongosh --quiet --norc mongo/relay --eval 'db.auth("relay",process.env.TEST_AUTH); print(db.k.findOne().n)' | grep -q 7319`},
}
