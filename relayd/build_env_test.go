package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncodeBuildEnvArgValueSortsAndQuotes(t *testing.T) {
	encoded := encodeBuildEnvArgValue(map[string]string{
		"Z_VAR": "two words",
		"A_VAR": "it's-on",
	})
	if encoded == "" {
		t.Fatal("expected encoded build env")
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode build env: %v", err)
	}
	got := string(decoded)
	want := "export A_VAR='it'\"'\"'s-on'\nexport Z_VAR='two words'\n"
	if got != want {
		t.Fatalf("unexpected build env script:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestInjectBuildEnvIntoDockerfileWrapsRunSteps(t *testing.T) {
	src := strings.Join([]string{
		"FROM node:22 AS builder",
		"RUN --mount=type=cache,target=/root/.npm npm ci",
		"RUN npm run build",
		"FROM nginx:alpine",
		"COPY --from=builder /app/dist /usr/share/nginx/html",
		"",
	}, "\n")
	got := injectBuildEnvIntoDockerfile(src, "YWJj", false)
	if !strings.Contains(got, "ARG "+relayBuildEnvArg+"\nRUN --mount=type=cache,target=/root/.npm /bin/sh -c ") {
		t.Fatalf("expected build arg and wrapped cache run, got:\n%s", got)
	}
	if !strings.Contains(got, `exec /bin/sh -c '"'"'npm run build'"'"'`) {
		t.Fatalf("expected wrapped shell run, got:\n%s", got)
	}
	if strings.Contains(got, "ARG "+relayBuildEnvArg+"=YWJj") {
		t.Fatalf("did not expect embedded default for docker build wrapper, got:\n%s", got)
	}
}

func TestInjectBuildEnvIntoDockerfileWrapsExecRunSteps(t *testing.T) {
	src := strings.Join([]string{
		"FROM node:22 AS builder",
		`RUN ["npm","run","build"]`,
		`RUN --mount=type=cache,target=/root/.npm ["npm","ci"]`,
		"",
	}, "\n")
	got := injectBuildEnvIntoDockerfile(src, "YWJj", false)
	if !strings.Contains(got, `RUN ["/bin/sh","-c","if [ -n \"${RELAY_BUILD_ENV_B64:-}\" ]; then eval \"$(printf '%s' \"$RELAY_BUILD_ENV_B64\" | base64 -d)\"; fi; exec \"$0\" \"$@\"","npm","run","build"]`) {
		t.Fatalf("expected wrapped exec-form run, got:\n%s", got)
	}
	if !strings.Contains(got, `RUN --mount=type=cache,target=/root/.npm ["/bin/sh","-c","if [ -n \"${RELAY_BUILD_ENV_B64:-}\" ]; then eval \"$(printf '%s' \"$RELAY_BUILD_ENV_B64\" | base64 -d)\"; fi; exec \"$0\" \"$@\"","npm","ci"]`) {
		t.Fatalf("expected wrapped exec-form run with flags, got:\n%s", got)
	}
}

func TestInjectBuildEnvPreservesNextBuildCacheMount(t *testing.T) {
	content := "# syntax=docker/dockerfile:1.7\nFROM node:22-bookworm-slim AS builder\nWORKDIR /app\n" +
		"RUN --mount=type=cache,id=ethrealm-next-webpack,target=/app/.next/cache,sharing=locked \\\n" +
		"    NODE_OPTIONS=\"--max-old-space-size=4096\" npm run build:standalone\n"
	got := injectBuildEnvIntoDockerfile(content, "YWJj", false)
	if !strings.HasPrefix(got, "# syntax=docker/dockerfile:1.7\n") ||
		!strings.Contains(got, "RUN --mount=type=cache,id=ethrealm-next-webpack,target=/app/.next/cache,sharing=locked /bin/sh -c ") ||
		!strings.Contains(got, "npm run build:standalone") {
		t.Fatalf("build env wrapping lost persistent Next.js cache: %s", got)
	}
}

func TestPrepareBuildDockerfileWithEnvCreatesWrappedCopy(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(orig, []byte("FROM alpine\nRUN echo hello\n"), 0644); err != nil {
		t.Fatalf("write original dockerfile: %v", err)
	}
	wrapped, cleanup, err := prepareBuildDockerfileWithEnv(dir, "", "YWJj", true)
	if err != nil {
		t.Fatalf("prepare wrapped dockerfile: %v", err)
	}
	defer cleanup()
	if wrapped == orig {
		t.Fatal("expected temp dockerfile path")
	}
	content, err := os.ReadFile(wrapped)
	if err != nil {
		t.Fatalf("read wrapped dockerfile: %v", err)
	}
	text := string(content)
	if !strings.Contains(text, "ARG "+relayBuildEnvArg+"=YWJj") {
		t.Fatalf("expected embedded default build arg, got:\n%s", text)
	}
	if !strings.Contains(text, `exec /bin/sh -c '"'"'echo hello'"'"'`) {
		t.Fatalf("expected wrapped run command, got:\n%s", text)
	}
}

func TestInjectBuildSecretUsesSecretMountNotBuildArg(t *testing.T) {
	src := "FROM node:22 AS builder\nUSER node\nRUN --mount=type=cache,target=/root/.npm npm ci\nRUN [\"npm\",\"run\",\"build\"]\n"
	got := injectBuildSecretIntoDockerfile(src)
	if strings.Contains(got, relayBuildEnvArg) {
		t.Fatalf("docker builds must not reference the encoded env arg:\n%s", got)
	}
	if !strings.Contains(got, "FROM node:22 AS builder\nARG "+relayBuildEnvRevArg+"\n") {
		t.Fatalf("expected revision arg after FROM:\n%s", got)
	}
	mount := "RUN --mount=type=secret,id=" + relayBuildSecretID + ",mode=0444 --mount=type=cache,target=/root/.npm /bin/sh -c "
	if !strings.Contains(got, mount) || !strings.Contains(got, ". "+relayBuildSecretPath) {
		t.Fatalf("expected secret mount before existing flags:\n%s", got)
	}
	if !strings.Contains(got, `RUN --mount=type=secret,id=relay_build_env,mode=0444 ["/bin/sh","-c","if [ -r /run/secrets/relay_build_env ]; then . /run/secrets/relay_build_env; fi; exec \"$0\" \"$@\"","npm","run","build"]`) {
		t.Fatalf("expected wrapped exec-form run:\n%s", got)
	}
}

func TestWrappedDockerfileStaysOutsideBuildContext(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\nCOPY . .\nRUN echo hi\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for name, prepare := range map[string]func() (string, func(), error){
		"docker":  func() (string, func(), error) { return prepareBuildDockerfileWithSecret(dir, "") },
		"station": func() (string, func(), error) { return prepareBuildDockerfileWithEnv(dir, "", "c2VjcmV0", true) },
	} {
		path, cleanup, err := prepare()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rel, relErr := filepath.Rel(dir, path); relErr == nil && !strings.HasPrefix(rel, "..") {
			t.Fatalf("%s: wrapped Dockerfile %s is inside the build context and would be copied into the image", name, path)
		}
		cleanup()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: cleanup left %s", name, path)
		}
	}
}

func TestBuildEnvRevisionIsKeyedAndChangesWithValues(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	a := buildEnvRevision(buildEnvScript(map[string]string{"API_KEY": "one"}), key)
	b := buildEnvRevision(buildEnvScript(map[string]string{"API_KEY": "two"}), key)
	if a == b || strings.Contains(a, "one") {
		t.Fatalf("revision must change with values and not contain them: %s %s", a, b)
	}
	if a == buildEnvRevision(buildEnvScript(map[string]string{"API_KEY": "one"}), []byte("other-key-other-key-other-key-00")) {
		t.Fatal("revision must depend on the server key")
	}
}

func TestBuildSecretFileIsPrivateAndRemoved(t *testing.T) {
	path, cleanup, err := writeBuildSecretFile("export A='b'\n")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "export A='b'\n" {
		t.Fatalf("secret file content %q, %v", data, err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("secret file not removed")
	}
}
