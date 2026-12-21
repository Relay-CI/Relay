package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureProject(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		mustWriteTestFile(t, path, content)
	}
	return dir
}

func TestAutomaticProjectDetection(t *testing.T) {
	for _, tc := range []struct {
		want  string
		files map[string]string
	}{
		{"node-vite", map[string]string{"package.json": `{"devDependencies":{"vite":"7"},"scripts":{"build":"vite build"}}`}},
		{"node-next", map[string]string{"package.json": `{"dependencies":{"next":"15"}}`}},
		{"python", map[string]string{"app.py": "print(1)"}},
		{"static", map[string]string{"index.html": "", "package.json": "{}", "Makefile": "", "vendor/pkg/lib.c": ""}},
		{"node-generic", map[string]string{"package.json": "{}", "src/server.js": ""}},
	} {
		t.Run(tc.want, func(t *testing.T) {
			dir := fixtureProject(t, tc.files)
			bp, names := chooseBuildpack(dir, defaultBuildpacks(), nil)
			if bp == nil || bp.Name() != tc.want {
				t.Fatalf("matched %v", names)
			}
			plan, err := bp.Plan(DeployRequest{}, dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = plan.WriteDockerfile(dir); err != nil {
				t.Fatal(err)
			}
			if tc.want == "node-generic" && plan.StartCmd != "node src/server.js" {
				t.Fatal(plan.StartCmd)
			}
			if tc.want == "node-vite" && !strings.HasPrefix(plan.InstallCmd, "npm install") {
				t.Fatal(plan.InstallCmd)
			}
		})
	}
}
func TestProjectRootAndExplicitKind(t *testing.T) {
	dir := fixtureProject(t, map[string]string{"apps/ui/package.json": `{"scripts":{"start":"node index.js"}}`, "apps/ui/vite.config.js": ""})
	root, err := discoverAppRoot(dir, defaultBuildpacks())
	if err != nil || root != "apps/ui" {
		t.Fatal(root, err)
	}
	bp, _ := chooseBuildpack(filepath.Join(dir, root), defaultBuildpacks(), &RelayConfig{Kind: "node"})
	if bp == nil || bp.Name() != "node-generic" {
		t.Fatal(bp)
	}
	mustWriteTestFile(t, filepath.Join(dir, "apps/ui/package-lock.json"), "{}")
	if !strings.HasPrefix(nodeInstallCmd(filepath.Join(dir, root)), "npm ci") {
		t.Fatal("lockfile ignored")
	}
	if err := os.Mkdir(filepath.Join(dir, "backend"), 0755); err != nil {
		t.Fatal(err)
	}
	mustWriteTestFile(t, filepath.Join(dir, "backend/main.py"), "")
	if _, err = discoverAppRoot(dir, defaultBuildpacks()); err == nil {
		t.Fatal("ambiguous apps must not be selected silently")
	}
}

func TestStaticSandboxRuntime(t *testing.T) {
	for _, kind := range []string{"static", "vite-static", "next-export", "expo-web", "wasm-static"} {
		t.Run(kind, func(t *testing.T) {
			dir := fixtureProject(t, map[string]string{"package.json": "{}", "index.html": ""})
			cfg := &RelayConfig{Kind: kind, ServicePort: 8181}
			bp, _ := chooseBuildpack(dir, defaultBuildpacks(), cfg)
			plan, err := bp.Plan(DeployRequest{}, dir, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err = plan.WriteDockerfile(dir); err != nil {
				t.Fatal(err)
			}
			df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile"))
			conf, _ := os.ReadFile(filepath.Join(dir, "default.conf"))
			if !strings.Contains(string(conf), "listen 8181;") || plan.ServicePort != 8181 {
				t.Fatal(string(conf))
			}
			for _, want := range []string{"EXPOSE 8181", "USER 101:101", `ENTRYPOINT ["nginx"`, "pid /tmp/nginx.pid", "client_body_temp_path /tmp/", "proxy_temp_path /tmp/", "fastcgi_temp_path /tmp/", "uwsgi_temp_path /tmp/", "scgi_temp_path /tmp/"} {
				if !strings.Contains(string(df), want) {
					t.Errorf("missing %s in %s", want, df)
				}
			}
		})
	}
}

func TestGoBackendWithWebAssets(t *testing.T) {
	dir := fixtureProject(t, map[string]string{"backend/go.mod": "module demo\n\ngo 1.25.0\n", "backend/signalling/main.go": "package main\nfunc main(){}", "backend/migrations/001.sql": "", "web-client/index.html": ""})
	bp, _ := chooseBuildpack(dir, defaultBuildpacks(), nil)
	if bp == nil || bp.Name() != "go" {
		t.Fatal(bp)
	}
	plan, err := bp.Plan(DeployRequest{}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = plan.WriteDockerfile(dir); err != nil {
		t.Fatal(err)
	}
	df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	for _, want := range []string{"COPY backend/go.mod ./", "COPY backend/ .", "-mod=mod", "-o /out/app ./signalling", "COPY backend/migrations /app/migrations", "COPY web-client /app/web-client"} {
		if !strings.Contains(string(df), want) {
			t.Errorf("missing %s in %s", want, df)
		}
	}
}

func TestSampleProjectBuildpacks(t *testing.T) {
	for app, want := range map[string]string{
		"go": "go", "python": "python", "fastapi": "python", "node": "node-generic", "vite": "node-vite", "static": "static", "wasm": "wasm-static", "dotnet": "dotnet", "java": "java", "rust": "rust", "c": "c-cpp", "cpp": "c-cpp",
	} {
		t.Run(app, func(t *testing.T) {
			dir := filepath.Join("..", "smoke-apps", app+"-basic")
			if !realDirectory(dir) {
				t.Skip("samples unavailable")
			}
			bp, matches := chooseBuildpack(dir, defaultBuildpacks(), nil)
			if bp == nil || bp.Name() != want {
				t.Fatalf("expected %s, matched %v", want, matches)
			}
		})
	}
}

func TestStaticDockerSandbox(t *testing.T) {
	if os.Getenv("RELAY_TEST_DOCKER") != "1" {
		t.Skip("set RELAY_TEST_DOCKER=1 to run container smoke test")
	}
	dir := fixtureProject(t, map[string]string{"index.html": "relay-ok"})
	plan, err := (&StaticBuildpack{}).Plan(DeployRequest{}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = plan.WriteDockerfile(dir); err != nil {
		t.Fatal(err)
	}
	tag := fmt.Sprintf("relay-static-test:%d", time.Now().UnixNano())
	docker := func(args ...string) string {
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	docker("build", "-t", tag, dir)
	defer exec.Command("docker", "image", "rm", tag).Run()
	id := docker("run", "-d", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only", "--tmpfs", "/tmp:rw,noexec,nosuid,size=64m", tag)
	defer exec.Command("docker", "rm", "-f", id).Run()
	for i := 0; i < 20; i++ {
		out, err := exec.Command("docker", "exec", id, "wget", "-qO-", "http://127.0.0.1/").Output()
		if err == nil && string(out) == "relay-ok" {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal(docker("logs", id))
}
