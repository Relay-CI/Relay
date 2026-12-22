package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A direct lane with zero_downtime publishes its port from a small nginx
// stream proxy instead of the app container. A deploy starts the new release
// beside the old one, points the proxy at it and reloads nginx. Existing TCP
// connections stay on the old release until they close or the drain time ends.
// UDP datagrams move to the new release at once. The app sees the proxy's
// address unless proxy_protocol is on (TCP only).
type directProxySettings struct {
	Enabled       bool
	ProxyProtocol bool
	DrainSeconds  int
}

const defaultDirectDrainSeconds = 60

func migrateDirectProxyTable(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS lane_direct_proxy (
		app TEXT NOT NULL,
		env TEXT NOT NULL,
		branch TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 0,
		proxy_protocol INTEGER NOT NULL DEFAULT 0,
		drain_seconds INTEGER NOT NULL DEFAULT 60,
		updated_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (app, env, branch)
	)`)
	return err
}

func (s *Server) getDirectProxy(app string, env DeployEnv, branch string) directProxySettings {
	var p directProxySettings
	err := s.db.QueryRow(`SELECT enabled, proxy_protocol, drain_seconds FROM lane_direct_proxy WHERE app=? AND env=? AND branch=?`,
		app, string(env), branch).Scan(&p.Enabled, &p.ProxyProtocol, &p.DrainSeconds)
	if err != nil {
		return directProxySettings{DrainSeconds: defaultDirectDrainSeconds}
	}
	return p
}

func (s *Server) saveDirectProxy(app string, env DeployEnv, branch string, p directProxySettings) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO lane_direct_proxy (app, env, branch, enabled, proxy_protocol, drain_seconds, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		app, string(env), branch, p.Enabled, p.ProxyProtocol, p.DrainSeconds, time.Now().UnixMilli())
	return err
}

// directProxyFromConfig validates the relay.config.json fields for a mode.
func directProxyFromConfig(cfg *RelayConfig, mode string) (directProxySettings, error) {
	p := directProxySettings{DrainSeconds: defaultDirectDrainSeconds}
	if cfg == nil {
		return p, nil
	}
	p.Enabled, p.ProxyProtocol = cfg.ZeroDowntime, cfg.ProxyProtocol
	if cfg.DrainSeconds != 0 {
		p.DrainSeconds = cfg.DrainSeconds
	}
	switch {
	case p.Enabled && mode != "tcp" && mode != "udp" && mode != "tcp+udp":
		return p, fmt.Errorf("zero_downtime applies to tcp, udp and tcp+udp services")
	case p.ProxyProtocol && (!p.Enabled || mode == "udp"):
		return p, fmt.Errorf("proxy_protocol needs zero_downtime and a TCP listener")
	case p.DrainSeconds < 0 || p.DrainSeconds > 3600:
		return p, fmt.Errorf("drain_seconds must be between 0 and 3600")
	}
	return p, nil
}

func directProxyContainerName(app string, env DeployEnv, branch string) string {
	return appBaseContainerName(app, env, branch) + "__l4"
}

func (s *Server) directProxyConfigPath(app string, env DeployEnv, branch string) string {
	dir := filepath.Join(s.dataDir, "edge-proxy")
	mustMkdir(dir)
	return filepath.Join(dir, fmt.Sprintf("%s__%s__%s.stream.conf", safe(app), safe(string(env)), safe(branch)))
}

// directProxyConfig listens on the host port inside the proxy container, so
// the published mapping is host:host and nginx never needs a privileged port.
func directProxyConfig(mode string, hostPort int, upstream string, servicePort int, p directProxySettings) string {
	var conf strings.Builder
	conf.WriteString("worker_processes 1;\n")
	conf.WriteString("pid /tmp/nginx.pid;\n")
	conf.WriteString("error_log /dev/stderr warn;\n")
	fmt.Fprintf(&conf, "worker_shutdown_timeout %ds;\n", p.DrainSeconds)
	conf.WriteString("events { worker_connections 4096; }\n")
	conf.WriteString("stream {\n")
	target := fmt.Sprintf("%s:%d", upstream, servicePort)
	if mode != "udp" {
		fmt.Fprintf(&conf, "  server {\n    listen %d;\n    proxy_pass %s;\n    proxy_connect_timeout 5s;\n    proxy_timeout 24h;\n", hostPort, target)
		if p.ProxyProtocol {
			conf.WriteString("    proxy_protocol on;\n")
		}
		conf.WriteString("  }\n")
	}
	if mode != "tcp" {
		fmt.Fprintf(&conf, "  server {\n    listen %d udp;\n    proxy_pass %s;\n    proxy_timeout 60s;\n  }\n", hostPort, target)
	}
	conf.WriteString("}\n")
	return conf.String()
}

func directProxyBindings(mode string, hostPort int) []string {
	var out []string
	if mode != "udp" {
		out = append(out, fmt.Sprintf("%d:%d/tcp", hostPort, hostPort))
	}
	if mode != "tcp" {
		out = append(out, fmt.Sprintf("%d:%d/udp", hostPort, hostPort))
	}
	return out
}

func (s *Server) directProxySpec(req DeployRequest, network, configPath string) ContainerSpec {
	return ContainerSpec{
		Name:             directProxyContainerName(req.App, req.Env, req.Branch),
		Image:            getenv("RELAY_NGINX_IMAGE", "nginx:alpine"),
		Network:          network,
		RestartPolicy:    "always",
		Volumes:          []string{fmt.Sprintf("%s:/etc/nginx/nginx.conf:ro", dockerPath(configPath))},
		PortBindings:     directProxyBindings(req.Mode, req.HostPort),
		User:             "101:101",
		NoNewPrivileges:  true,
		DropCapabilities: []string{"ALL"},
		ReadOnlyRootFS:   true,
		PIDsLimit:        128,
		Tmpfs:            []string{"/tmp:rw,noexec,nosuid,size=16m,mode=1777"},
	}
}

// reloadDirectProxy writes the new target and reloads nginx. The file is
// bind-mounted, so it is rewritten in place; on failure the previous text is
// restored so a later restart does not pick up a broken config.
func (s *Server) reloadDirectProxy(name, configPath, conf string) error {
	previous, _ := os.ReadFile(configPath)
	if err := os.WriteFile(configPath, []byte(conf), 0644); err != nil {
		return err
	}
	for _, args := range [][]string{{"nginx", "-t"}, {"nginx", "-s", "reload"}} {
		if out, err := s.runtime.Exec(name, args); err != nil {
			_ = os.WriteFile(configPath, previous, 0644)
			return fmt.Errorf("proxy %s: %v (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// retireDirectSlot removes the old release once nginx has drained it.
// resumeLaneDrains repeats this if relayd restarts first.
func (s *Server) retireDirectSlot(req DeployRequest, slot string, drain time.Duration) {
	var retire func()
	retire = func() {
		// A running deploy may be starting its candidate in this slot. It
		// either takes over or is removed, and the next check sees which.
		release, ok := s.claimLane(req.App, req.Env, req.Branch)
		if !ok {
			time.AfterFunc(5*time.Second, retire)
			return
		}
		defer release()
		lock := s.edgeProxyLock(req.App, req.Env, req.Branch)
		lock.Lock()
		defer lock.Unlock()
		if st, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && st != nil && normalizeActiveSlot(st.ActiveSlot) == slot {
			return
		}
		s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, slot)
	}
	if drain <= 0 {
		s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, slot)
		return
	}
	time.AfterFunc(drain+2*time.Second, retire)
}
