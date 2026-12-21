package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func chooseBuildpack(dir string, packs []Buildpack, cfg *RelayConfig) (Buildpack, []string) {
	kind := ""
	if cfg != nil {
		kind = strings.ToLower(strings.TrimSpace(cfg.Kind))
	}
	aliases := map[string]string{"node": "node-generic", "vite": "node-vite", "vite-static": "node-vite", "next": "node-next", "next-classic": "node-next", "next-export": "node-next", "react-router": "remix", "laravel": "php", "bun-generic": "bun", "django": "python", "fastapi": "python", "flask": "python", "sinatra": "ruby", "rails": "ruby", "spring-boot": "java", "jvm": "java", "cpp": "c-cpp", "c": "c-cpp"}
	if alias := aliases[kind]; alias != "" {
		kind = alias
	}
	var matches []string
	var selected Buildpack
	for _, bp := range packs {
		if kind != "" && kind != "auto" {
			if strings.EqualFold(kind, bp.Name()) {
				return bp, []string{bp.Name()}
			}
			if p, ok := bp.(*PluginBuildpack); ok {
				rules := p.plugin.DetectRules
				for _, name := range append([]string{rules.Kind, p.plugin.PlanSpec.Kind}, rules.Kinds...) {
					if strings.EqualFold(name, kind) {
						return bp, []string{bp.Name()}
					}
				}
			}
			continue
		}
		if !bp.Detect(dir, cfg) {
			continue
		}
		matches = append(matches, bp.Name())
		if selected == nil {
			selected = bp
		}
	}
	return selected, matches
}

func plainNodeManifest(dir string) bool {
	pkg, _, _ := readPackageManifest(dir)
	return pkg != nil && pkg.Scripts["start"] == "" && pkg.Scripts["build"] == "" && !strings.HasPrefix(nodeDefaultStartCmd(dir), "node ")
}

// Only infer one independent app. Multiple candidates need an explicit selection.
func discoverAppRoot(root string, packs []Buildpack) (string, error) {
	var candidates []string
	for _, parent := range []string{"", "apps", "services", "packages"} {
		base := filepath.Join(root, parent)
		if !realDirectory(base) {
			continue
		}
		entries, _ := os.ReadDir(base)
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if parent == "" {
				switch e.Name() {
				case "api", "backend", "frontend", "client", "server", "web", "app", "website", "web-client":
				default:
					continue
				}
			}
			dir := filepath.Join(base, e.Name())
			bp, _ := chooseBuildpack(dir, packs, nil)
			if bp == nil && len(candidateDockerfiles(dir)) == 0 {
				continue
			}
			if bp != nil && bp.Name() == "node-generic" && plainNodeManifest(dir) && len(candidateDockerfiles(dir)) == 0 {
				continue
			}
			candidates = append(candidates, filepath.ToSlash(filepath.Join(parent, e.Name())))
		}
	}
	if len(candidates) > 1 {
		return "", fmt.Errorf("multiple applications found (%s). Set project_root in relay.config.json", strings.Join(candidates, ", "))
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	return "", nil
}

func realDirectory(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir()
}

func goModulePrefix(root string) string {
	if !fileExists(filepath.Join(root, "go.mod")) && realDirectory(filepath.Join(root, "backend")) && fileExists(filepath.Join(root, "backend", "go.mod")) && realDirectory(filepath.Join(root, "web-client")) && fileExists(filepath.Join(root, "web-client", "index.html")) && !fileExists(filepath.Join(root, "web-client", "package.json")) {
		return "backend/"
	}
	return ""
}

var safeGoFolder = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func goMainTarget(root string) (string, error) {
	var targets []string
	for _, parent := range []string{"", "cmd"} {
		base := filepath.Join(root, parent)
		if !realDirectory(base) {
			continue
		}
		dirs, _ := os.ReadDir(base)
		if parent == "" && goMainPackage(base) {
			return "./", nil
		}
		for _, dir := range dirs {
			if !dir.IsDir() || !safeGoFolder.MatchString(dir.Name()) || dir.Name() == "vendor" || dir.Name() == "node_modules" || dir.Name() == "testdata" {
				continue
			}
			path := filepath.Join(base, dir.Name())
			if !fileExists(filepath.Join(path, "go.mod")) && goMainPackage(path) {
				targets = append(targets, "./"+filepath.ToSlash(filepath.Join(parent, dir.Name())))
			}
		}
	}
	if len(targets) > 1 {
		return "", fmt.Errorf("multiple Go commands (%s). Set build_cmd to build one with -o /out/app", strings.Join(targets, ", "))
	}
	if len(targets) == 1 {
		return targets[0], nil
	}
	return "./", nil
}
func goMainPackage(dir string) bool {
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, f.Name()), nil, parser.PackageClauseOnly)
		if err == nil && parsed.Name.Name == "main" {
			return true
		}
	}
	return false
}
