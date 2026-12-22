package main

import "errors"

// Shared request/response types for the vessel daemon HTTP API.
// Defined here (no build tag) so both station_agent_windows.go and
// station_agent_other.go can reference them without duplication.

// agentRunContainerReq is sent to POST /container/run.
type agentRunContainerReq struct {
	App        string   `json:"app"`
	Image      string   `json:"image"`
	Command    []string `json:"command,omitempty"`
	Env        []string `json:"env,omitempty"` // KEY=VALUE pairs
	Volumes    []string `json:"volumes,omitempty"`
	ExtraHosts []string `json:"extra_hosts,omitempty"`
	NetMode    string   `json:"net_mode,omitempty"`
	Restart    string   `json:"restart,omitempty"`
	Port       int      `json:"port,omitempty"`

	// Isolation and resource limits (Docker-compatible values). Older
	// daemons ignore unknown fields.
	Network      string   `json:"network,omitempty"`
	CPUs         string   `json:"cpus,omitempty"`
	Memory       string   `json:"memory,omitempty"`
	PidsLimit    int      `json:"pids_limit,omitempty"`
	User         string   `json:"user,omitempty"`
	ReadOnly     bool     `json:"read_only,omitempty"`
	Tmpfs        []string `json:"tmpfs,omitempty"`
	CapDrop      []string `json:"cap_drop,omitempty"`
	AllowPrivEsc bool     `json:"allow_privilege_escalation,omitempty"`
	Publish      bool     `json:"publish,omitempty"`
	StopGraceMS  int      `json:"stop_grace_ms,omitempty"`
}

type agentWaitReadyReq struct {
	ID        string `json:"id"`
	Path      string `json:"path,omitempty"`
	Strict    bool   `json:"strict,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

type agentWaitReadyResp struct {
	Ready     bool    `json:"ready"`
	ElapsedUS float64 `json:"elapsed_us"`
	Probes    int     `json:"probes"`
	Status    int     `json:"status,omitempty"`
	Error     string  `json:"error,omitempty"`
	ExitCode  *int    `json:"exit_code,omitempty"`
	LogTail   string  `json:"log_tail,omitempty"`
}

// agentStatsResp mirrors the daemon's GET /stats.
type agentStatsResp struct {
	Daemon struct {
		PID        int     `json:"pid"`
		RSSBytes   int64   `json:"rss_bytes"`
		CPUSeconds float64 `json:"cpu_seconds"`
		Uptime     float64 `json:"uptime_seconds"`
		Containers int     `json:"containers"`
		Supervised int     `json:"supervised"`
		Version    string  `json:"version"`
	} `json:"daemon"`
	Containers []struct {
		ID       string `json:"id"`
		App      string `json:"app"`
		PID      int    `json:"pid"`
		Running  bool   `json:"running"`
		ExitCode *int   `json:"exit_code,omitempty"`
		Restarts int    `json:"restarts"`
		IP       string `json:"ip,omitempty"`
		Port     int    `json:"port,omitempty"`
		Limits   struct {
			MemoryBytes int64   `json:"memory_bytes,omitempty"`
			CPUs        float64 `json:"cpus,omitempty"`
			PidsLimit   int     `json:"pids_limit,omitempty"`
		} `json:"limits"`
		Cgroup *struct {
			MemoryCurrent int64 `json:"memory_current"`
			MemoryPeak    int64 `json:"memory_peak,omitempty"`
			MemoryMax     int64 `json:"memory_max,omitempty"`
			CPUUsageUSec  int64 `json:"cpu_usage_usec"`
			PidsCurrent   int64 `json:"pids_current"`
			OOMKills      int64 `json:"oom_kills"`
		} `json:"cgroup,omitempty"`
	} `json:"containers"`
}

var errAgentUnsupported = errors.New("station daemon does not support this operation")
var errAgentLegacyProxy = errors.New("station proxy was started by an older release")

// agentRunContainerResp is the response from POST /container/run.
type agentRunContainerResp struct {
	ID   string `json:"id"`
	PID  int    `json:"pid"`
	Port int    `json:"port"`
	IP   string `json:"ip,omitempty"`
	// HostPort is the daemon's pre-forwarded loopback port for a published
	// bridge container (0 from daemons without publishing).
	HostPort int `json:"host_port,omitempty"`
}

// agentProxyReq is sent to POST /proxy/start and POST /proxy/swap.
type agentProxyReq struct {
	App              string   `json:"app"`
	Port             int      `json:"port,omitempty"`
	Transport        string   `json:"transport,omitempty"`
	ActiveUpstreams  []string `json:"active_upstreams,omitempty"`
	StandbyUpstreams []string `json:"standby_upstreams,omitempty"`
	ActiveUpstream   string   `json:"active_upstream"`
	StandbyUpstream  string   `json:"standby_upstream,omitempty"`
	ActiveSlot       string   `json:"active_slot,omitempty"`
	StandbySlot      string   `json:"standby_slot,omitempty"`
	TrafficMode      string   `json:"traffic_mode,omitempty"`
	CookieName       string   `json:"cookie_name,omitempty"`
	PublicHost       string   `json:"public_host,omitempty"`
	AuthURL          string   `json:"auth_url,omitempty"`
	SessionURL       string   `json:"session_url,omitempty"`
	SessionToken     string   `json:"session_token,omitempty"`
	AccessPolicy     string   `json:"access_policy,omitempty"`
	IPAllowlist      string   `json:"ip_allowlist,omitempty"`
	TrustForwarded   bool     `json:"trust_forwarded,omitempty"`
	ClearStandby     bool     `json:"clear_standby,omitempty"`
	ClearPublicHost  bool     `json:"clear_public_host,omitempty"`
}
