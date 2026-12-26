package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func parseText(t *testing.T, text string) (*Dockerfile, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return ParseDockerfile(path)
}

func TestDockerfileRunHeredoc(t *testing.T) {
	const body = "server {\n    listen 3000;\n    # USER nobody\n    try_files $uri \\\n      /index.html;\n\n}\n"
	for name, tc := range map[string]struct{ in, want string }{
		"redirect":     {"RUN cat > /a.conf <<'EOF'\n" + body + "EOF\n", "cat > /a.conf <<'EOF'\n" + body + "EOF"},
		"windows ends": {strings.ReplaceAll("RUN cat > /a.conf <<'EOF'\n"+body+"EOF\n", "\n", "\r\n"), "cat > /a.conf <<'EOF'\n" + body + "EOF"},
		"two":          {"RUN cat <<A > /a && cat <<B > /b\n1\nA\n2\nB\n", "cat <<A > /a && cat <<B > /b\n1\nA\n2\nB"},
		"tabs":         {"RUN cat <<-EOF > /a\n\thi\n\tEOF\n", "cat <<-EOF > /a\n\thi\n\tEOF"},
		"script":       {"RUN <<EOF\nset -e\necho $HOME\nEOF\n", "set -e\necho $HOME\n"},
		"interpreter":  {"RUN <<EOF\n#!/usr/bin/env python3\nprint(1)\nEOF\n", "/usr/bin/env python3 <<'EOF'\n#!/usr/bin/env python3\nprint(1)\nEOF"},
		"not heredocs": {"RUN echo \"a <<EOF\" $((1<<2)) && cat <<<x\n", "echo \"a <<EOF\" $((1<<2)) && cat <<<x"},
	} {
		df, err := parseText(t, "FROM alpine\r\n"+tc.in+"USER 101\n")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ins := df.LastStage().Instructions
		if len(ins) != 2 || ins[0].Shell != tc.want || ins[1].Path != "101" {
			t.Errorf("%s: got %q\nwant %q", name, ins, tc.want)
		}
	}
	for name, in := range map[string]string{
		"unterminated": "RUN cat > /a <<EOF\nhi\n",
		"copy":         "COPY <<EOF /a.conf\nhi\nEOF\n",
	} {
		if _, err := parseText(t, "FROM alpine\n"+in); err == nil {
			t.Errorf("%s: want an error, not a silently different image", name)
		}
	}
}
