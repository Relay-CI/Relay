package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecretExportCanBeImportedAgain(t *testing.T) {
	values := map[string]string{
		"PLAIN": "abc=1", "EMPTY": "", "SPACES": "  edge  ", "HASH": "a #b", "DOLLAR": `p$a\n`,
		"QUOTED": `"in quotes"`, "JSON": `{"a":"it's"}`, "ALL": "a\"b'c`d", "BACKTICK": "`x`",
		"PEM":   "-----BEGIN KEY-----\nab#c=\n\n  indented\nA=B\n-----END KEY-----\n",
		"LINES": "it's\n\"two\"",
	}
	var b strings.Builder
	for key, value := range values {
		quoted, err := quoteEnvValue(value)
		if err != nil {
			t.Fatal(key, err)
		}
		b.WriteString(key + "=" + quoted + "\n")
	}
	got, err := parseRawSecretEnvText(b.String())
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range values {
		if got[key] != want {
			t.Errorf("%s: got %q, want %q", key, got[key], want)
		}
	}
	if len(got) != len(values) {
		t.Errorf("got %d keys, want %d", len(got), len(values))
	}
	if _, err := quoteEnvValue("a\"\n'`"); err == nil {
		t.Error("a value that cannot be written must be refused")
	}
	// Stray quotes do not swallow the next setting.
	got, err = parseRawSecretEnvText("A=\"open\nB=\"x\"\nC='\nD=1")
	if err != nil || got["A"] != `"open` || got["B"] != "x" || got["C"] != "'" || got["D"] != "1" {
		t.Errorf("stray quotes: %q %v", got, err)
	}
}

func TestSecretExportHandler(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.setRelaySecretKey("k", "env")
	for _, row := range [][]string{{"demo", "prod", "main", "A", "one"}, {"demo", "dev", "main", "A", "two"}, {"shop", "", "", "B", "three"}} {
		enc, err := s.encryptSecret(row[4])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO app_secrets(app,env,branch,key,value) VALUES(?,?,?,?,?)`, row[0], row[1], row[2], row[3], enc); err != nil {
			t.Fatal(err)
		}
	}
	do := func(method, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleSecretExport(rec, httptest.NewRequest(method, "/api/admin/secrets/export", strings.NewReader(body)))
		return rec
	}
	if rec := do(http.MethodGet, ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "one") || strings.Count(rec.Body.String(), `"count":1`) != 3 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	all := do(http.MethodPost, "")
	for _, want := range []string{"# demo / dev / main\nA=two", "# demo / prod / main\nA=one", "# shop / all environments / all branches\nB=three"} {
		if !strings.Contains(all.Body.String(), want) {
			t.Errorf("missing %q in %s", want, all.Body)
		}
	}
	if all.Header().Get("Cache-Control") != "no-store" {
		t.Error("an export must not be cached")
	}
	one := do(http.MethodPost, `{"app":"demo","env":"prod","branch":"main"}`).Body.String()
	if !strings.Contains(one, "A=one") || strings.Contains(one, "two") || strings.Contains(one, "three") {
		t.Errorf("single lane: %s", one)
	}
	if rec := do(http.MethodPost, `{"app":"nope","env":"prod","branch":"main"}`); rec.Code != 404 {
		t.Errorf("unknown lane: %d", rec.Code)
	}
	var audits int
	var details string
	if err := s.db.QueryRow(`SELECT COUNT(*), group_concat(target||detail) FROM audit_log WHERE action='secret.export'`).Scan(&audits, &details); err != nil || audits != 2 || strings.Contains(details, "one") {
		t.Errorf("audit: %d %q %v", audits, details, err)
	}
	// One unreadable value stops the export instead of leaving a gap.
	if _, err := s.db.Exec(`UPDATE app_secrets SET value='enc:AAAA' WHERE app='shop'`); err != nil {
		t.Fatal(err)
	}
	if rec := do(http.MethodPost, ""); rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "A=one") || !strings.Contains(rec.Body.String(), "secret B") {
		t.Errorf("unreadable: %d %s", rec.Code, rec.Body)
	}
}
