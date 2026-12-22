package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Container runtime module: the shared interface and Docker adapter.
// ContainerRuntime abstracts Docker-backed container operations used by relayd.
// Per-lane engine selection can dispatch around this for experimental backends.
type ContainerRuntime interface {
	// RunDetached starts a container in the background.
	RunDetached(spec ContainerSpec) error
	// Remove stops and deletes a container (ignores not-found errors).
	Remove(name string)
	// ContainerExists reports whether the named container or target still exists.
	ContainerExists(name string) bool
	// IsRunning reports whether the named container is currently running.
	IsRunning(name string) bool
	// ContainerIP returns the first IP address found in the container's networks.
	ContainerIP(name string) string
	// PublishedPort returns the host-side port mapped to the given container port.
	PublishedPort(name string, containerPort int) int
	// Exec runs a command inside a running container and returns combined output.
	Exec(container string, cmd []string) ([]byte, error)
	// NetworkConnect attaches a running container to an additional network.
	NetworkConnect(container, network string) error
	// EnsureNetwork creates a bridge network if it does not already exist.
	EnsureNetwork(name string) error
	// RemoveNetwork deletes a network (ignores errors).
	RemoveNetwork(name string)
	// RemoveVolume deletes a named volume (ignores errors).
	RemoveVolume(name string)
	// Pull pulls an image from a registry (ignores errors).
	Pull(image string) error
	// Build builds an image from contextDir tagged as tag.
	// dockerfilePath may be "" to use the default Dockerfile in contextDir.
	// kind is the buildpack kind (e.g. "next-standalone", "go") used to pick
	// an appropriate memory limit for the build container on small hosts.
	// secrets maps a BuildKit secret id to a file on the build host.
	Build(ctx context.Context, tag, contextDir, dockerfilePath string, buildArgs map[string]string, secrets map[string]string, logw io.Writer, kind string) error
	// RemoveImage removes an image by reference (ignores errors).
	RemoveImage(ref string)
	// ListImages returns all image refs matching the given repository name.
	ListImages(repo string) ([]string, error)
	// LogStream opens a streaming log reader for the named container.
	LogStream(ctx context.Context, name string, tail int, since string) (io.ReadCloser, error)
}

// ContainerSpec describes a container to launch via ContainerRuntime.RunDetached.
type ContainerSpec struct {
	Name             string
	Image            string
	Network          string
	RestartPolicy    string        // "always", "unless-stopped", or "" (no --restart flag)
	Env              []string      // "KEY=VALUE" pairs
	Volumes          []string      // "source:target[:options]" bindings
	ExtraHosts       []string      // "name:ip" aliases to inject via /etc/hosts
	PortBindings     []string      // "hostSpec:containerPort" e.g. "127.0.0.1::3000"
	HealthArgs       []string      // pre-computed --health-* flag pairs (from healthArgs())
	Command          []string      // optional command override
	CPULimit         string        // docker --cpus value e.g. "0.5"
	MemLimit         string        // docker --memory value e.g. "512m"
	NoNewPrivileges  bool          // prevent setuid/file-capability privilege escalation
	DropCapabilities []string      // Linux capabilities removed from the container
	StopGrace        time.Duration // Station: time to exit after SIGTERM, zero for its default
	ReadOnlyRootFS   bool          // mount the image root filesystem read-only
	PIDsLimit        int           // maximum number of processes/threads (0 = Docker default)
	User             string        // optional numeric/name UID:GID override
	Tmpfs            []string      // writable in-memory mounts, e.g. /tmp:rw,noexec,nosuid,size=64m
	// NetworkAliases are extra DNS names on Network. Replicas of one slot share
	// a pool alias so the edge proxy's resolver round-robins across them.
	NetworkAliases []string
	// LogMaxSize/LogMaxFile cap json-file container logs. Empty means "use
	// Relay's default rotation when the daemon's driver supports it".
	LogMaxSize string
	LogMaxFile int
}

var (
	dockerLogDriverOnce sync.Once
	dockerLogDriver     string
)

// dockerSupportsLogRotation reports whether max-size/max-file are valid for
// the daemon's default log driver; passing them to e.g. journald fails the run.
func dockerSupportsLogRotation() bool {
	dockerLogDriverOnce.Do(func() {
		out, err := exec.Command("docker", "info", "--format", "{{.LoggingDriver}}").Output()
		if err == nil {
			dockerLogDriver = strings.TrimSpace(string(out))
		}
	})
	return dockerLogDriver == "json-file" || dockerLogDriver == "local"
}

// DockerRuntime implements ContainerRuntime by calling the local Docker CLI.
type DockerRuntime struct{}

func (r *DockerRuntime) RunDetached(spec ContainerSpec) error {
	if spec.LogMaxSize == "" && dockerSupportsLogRotation() {
		// Without a cap the json-file driver keeps every line forever; the edge
		// proxy logs one line per request, so a busy site fills the disk.
		spec.LogMaxSize, spec.LogMaxFile = "10m", 3
	}
	out, err := exec.Command("docker", dockerRunArgs(spec)...).CombinedOutput()
	if err != nil {
		if retry, ok := withoutViteTemp(spec, string(out)); ok {
			r.Remove(spec.Name) // Docker keeps the container it could not start
			return r.RunDetached(retry)
		}
		if builtByRelay(spec.Image) && strings.Contains(strings.ToLower(string(out)), "no such image") {
			return fmt.Errorf("image %s is no longer on this server; deploy the lane again to rebuild it", spec.Image)
		}
		return fmt.Errorf("docker run %s: %v — %s", spec.Name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// viteTempMount lets Vite write its config cache on a read-only root.
const viteTempMount = "/app/node_modules/.vite-temp:rw,noexec,nosuid,size=32m"

// withoutViteTemp drops that mount when Docker could not create it because the
// image has a file at /app, as many images with a single binary do.
func withoutViteTemp(spec ContainerSpec, output string) (ContainerSpec, bool) {
	i := slices.Index(spec.Tmpfs, viteTempMount)
	if i < 0 || !strings.Contains(output, "/.vite-temp") || !strings.Contains(output, "not a directory") {
		return spec, false
	}
	spec.Tmpfs = slices.Delete(slices.Clone(spec.Tmpfs), i, i+1)
	return spec, true
}

// builtByRelay reports whether the image exists only on this server. Its name
// must never be looked up in a registry, where it could belong to someone else.
func builtByRelay(image string) bool {
	return strings.HasPrefix(strings.TrimSpace(image), "relay/")
}

func dockerRunArgs(spec ContainerSpec) []string {
	args := []string{"run", "-d", "--name", spec.Name}
	if builtByRelay(spec.Image) {
		args = append(args, "--pull=never")
	}
	if spec.RestartPolicy != "" {
		args = append(args, "--restart="+spec.RestartPolicy)
	}
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
		for _, alias := range spec.NetworkAliases {
			if alias = strings.TrimSpace(alias); alias != "" {
				args = append(args, "--network-alias", alias)
			}
		}
	}
	if spec.LogMaxSize != "" {
		args = append(args, "--log-opt", "max-size="+spec.LogMaxSize)
		if spec.LogMaxFile > 0 {
			args = append(args, "--log-opt", "max-file="+strconv.Itoa(spec.LogMaxFile))
		}
	}
	for _, e := range spec.Env {
		args = append(args, "-e", e)
	}
	for _, v := range spec.Volumes {
		args = append(args, "-v", v)
	}
	for _, host := range spec.ExtraHosts {
		args = append(args, "--add-host", host)
	}
	for _, p := range spec.PortBindings {
		args = append(args, "-p", p)
	}
	if spec.CPULimit != "" {
		args = append(args, "--cpus="+spec.CPULimit)
	}
	if spec.MemLimit != "" {
		args = append(args, "--memory="+spec.MemLimit)
	}
	if spec.NoNewPrivileges {
		args = append(args, "--security-opt=no-new-privileges:true")
	}
	for _, capability := range spec.DropCapabilities {
		if capability = strings.TrimSpace(capability); capability != "" {
			args = append(args, "--cap-drop="+capability)
		}
	}
	if spec.ReadOnlyRootFS {
		args = append(args, "--read-only")
	}
	if spec.PIDsLimit > 0 {
		args = append(args, "--pids-limit="+strconv.Itoa(spec.PIDsLimit))
	}
	if user := strings.TrimSpace(spec.User); user != "" {
		args = append(args, "--user="+user)
	}
	for _, mount := range spec.Tmpfs {
		if mount = strings.TrimSpace(mount); mount != "" {
			args = append(args, "--tmpfs", mount)
		}
	}
	args = append(args, spec.HealthArgs...)
	args = append(args, spec.Image)
	args = append(args, spec.Command...)
	return args
}

func (r *DockerRuntime) Remove(name string) {
	_ = exec.Command("docker", "rm", "-f", name).Run()
}

// removeServiceContainer stops a companion before removing it. "docker rm -f"
// kills at once, and a database such as Redis then loses every write since its
// last save even though its volume is kept.
func removeServiceContainer(runtime ContainerRuntime, name string) {
	if _, ok := runtime.(*DockerRuntime); ok && strings.TrimSpace(name) != "" {
		_ = exec.Command("docker", "stop", "-t", "30", name).Run()
	}
	runtime.Remove(name)
}

func (r *DockerRuntime) ContainerExists(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	out, err := exec.Command("docker", "inspect", name).CombinedOutput()
	if err != nil {
		return false
	}
	return len(out) > 0
}

func (r *DockerRuntime) IsRunning(name string) bool {
	out, err := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", name).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

func (r *DockerRuntime) ContainerIP(name string) string {
	out, err := exec.Command("docker", "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (r *DockerRuntime) PublishedPort(name string, containerPort int) int {
	format := fmt.Sprintf("{{with index .NetworkSettings.Ports %q}}{{(index . 0).HostPort}}{{end}}", fmt.Sprintf("%d/tcp", firstNonZero(containerPort, 3000)))
	out, err := exec.Command("docker", "inspect", "--format", format, name).CombinedOutput()
	if err != nil {
		return 0
	}
	port, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return port
}

func (r *DockerRuntime) Exec(container string, cmd []string) ([]byte, error) {
	args := append([]string{"exec", container}, cmd...)
	return exec.Command("docker", args...).CombinedOutput()
}

func (r *DockerRuntime) NetworkConnect(container, network string) error {
	out, err := exec.Command("docker", "network", "connect", network, container).CombinedOutput()
	if err != nil && strings.Contains(strings.ToLower(string(out)), "already exists in network") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("docker network connect %s %s: %w (%s)", network, container, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (r *DockerRuntime) EnsureNetwork(name string) error {
	out, _ := exec.Command("docker", "network", "inspect", name).CombinedOutput()
	if strings.Contains(string(out), `"Name"`) {
		return nil
	}
	out, err := exec.Command("docker", "network", "create", "--driver", "bridge", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker network create: %v — %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (r *DockerRuntime) RemoveNetwork(name string) {
	_ = exec.Command("docker", "network", "rm", name).Run()
}

func (r *DockerRuntime) RemoveVolume(name string) {
	if strings.TrimSpace(name) == "" {
		return
	}
	_ = exec.Command("docker", "volume", "rm", "-f", name).Run()
}

func (r *DockerRuntime) Pull(image string) error {
	if strings.TrimSpace(image) == "" {
		return nil
	}
	return exec.Command("docker", "pull", image).Run()
}

func (r *DockerRuntime) Build(ctx context.Context, tag, contextDir, dockerfilePath string, buildArgs map[string]string, secrets map[string]string, logw io.Writer, kind string) error {
	args := []string{"build", "-t", tag}
	if dockerfilePath != "" {
		args = append(args, "-f", dockerfilePath)
	}
	// Buildpack-aware memory limit: Node/Next builds fork heavily during npm
	// install and Turbopack allocates outside the V8 heap, so they get 85% of
	// host RAM on small hosts. Other buildpacks are sized proportionally. A flat
	// 60% was causing spawn ENOMEM on 2 GB hosts because the container hit its
	// cgroup limit while forking npm child processes.
	// --memory-swap=-1 lets the build spill into any swap the host has instead
	// of hard-failing at the RAM cap; swap is provisioned automatically by
	// maybeEnableAutoSwap before the build starts.
	// RELAY_BUILD_MEMORY_LIMIT overrides the automatic sizing.
	if mem := strings.TrimSpace(os.Getenv("RELAY_BUILD_MEMORY_LIMIT")); mem != "" {
		args = append(args, "--memory="+mem)
		args = append(args, "--memory-swap=-1")
	} else if limitMB := buildMemLimitMB(kind); limitMB > 0 {
		args = append(args, fmt.Sprintf("--memory=%dm", limitMB))
		args = append(args, "--memory-swap=-1")
	}
	// A build runs beside the edge proxy and already-serving containers.  Keep
	// CPU headroom for them: without a quota, a compiler can occupy every core
	// long enough for upstream health checks to time out and turn into a 502.
	// Docker's cpu quota works for both the legacy builder and BuildKit's
	// Docker driver. RELAY_BUILD_CPU_LIMIT overrides this conservative default.
	if milli := buildCPUQuotaMilli(); milli > 0 {
		const period = 100000
		args = append(args,
			fmt.Sprintf("--cpu-period=%d", period),
			fmt.Sprintf("--cpu-quota=%d", milli*period/1000),
		)
	}
	if len(buildArgs) > 0 {
		keys := make([]string, 0, len(buildArgs))
		for key := range buildArgs {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			args = append(args, "--build-arg", fmt.Sprintf("%s=%s", key, buildArgs[key]))
		}
	}
	if len(secrets) > 0 {
		ids := make([]string, 0, len(secrets))
		for id := range secrets {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			args = append(args, "--secret", fmt.Sprintf("id=%s,src=%s", id, secrets[id]))
		}
	}
	args = append(args, ".")
	return runCmdLoggedEnvCtx(ctx, contextDir, logw, []string{"DOCKER_BUILDKIT=1"}, "docker", args...)
}

func (r *DockerRuntime) RemoveImage(ref string) {
	if strings.TrimSpace(ref) == "" {
		return
	}
	_ = exec.Command("docker", "image", "rm", "-f", ref).Run()
}

func (r *DockerRuntime) ListImages(repo string) ([]string, error) {
	out, err := exec.Command("docker", "images", repo, "--format", "{{.Repository}}:{{.Tag}}").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("list images %s: %v (%s)", repo, err, strings.TrimSpace(string(out)))
	}
	var result []string
	for _, line := range strings.Split(string(out), "\n") {
		img := strings.TrimSpace(line)
		if img != "" && img != "<none>:<none>" {
			result = append(result, img)
		}
	}
	return result, nil
}

func (r *DockerRuntime) LogStream(ctx context.Context, name string, tail int, since string) (io.ReadCloser, error) {
	args := []string{"logs", "--timestamps", "--tail", strconv.Itoa(tail), "-f"}
	if since != "" {
		args = append(args, "--since", since)
	}
	args = append(args, name)
	cmd := exec.CommandContext(ctx, "docker", args...)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		_ = pw.Close()
	}()
	return pr, nil
}

// ─────────────────────────────────────────────────────────────────────────────

// DockerContainerState is the runtime state of a Docker container.
type DockerContainerState struct {
	Running   bool
	Status    string // "running", "exited", "created", "paused", "restarting", "dead"
	OOMKilled bool
	ExitCode  int
	Paused    bool
}

// dockerInspectState returns the runtime state of a named container,
// or nil if the container does not exist or inspect fails.
func dockerInspectState(name string) *DockerContainerState {
	out, err := exec.Command("docker", "inspect",
		"--format", `{"running":{{.State.Running}},"status":"{{.State.Status}}","oom_killed":{{.State.OOMKilled}},"exit_code":{{.State.ExitCode}},"paused":{{.State.Paused}}}`,
		name).CombinedOutput()
	if err != nil {
		return nil
	}
	var st struct {
		Running   bool   `json:"running"`
		Status    string `json:"status"`
		OOMKilled bool   `json:"oom_killed"`
		ExitCode  int    `json:"exit_code"`
		Paused    bool   `json:"paused"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &st); err != nil {
		return nil
	}
	return &DockerContainerState{
		Running:   st.Running,
		Status:    st.Status,
		OOMKilled: st.OOMKilled,
		ExitCode:  st.ExitCode,
		Paused:    st.Paused,
	}
}

// dockerRestartContainer starts a stopped/exited container by name.
func dockerRestartContainer(name string) error {
	out, err := exec.Command("docker", "start", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker start %s: %v — %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
