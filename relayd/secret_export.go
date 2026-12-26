package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// secretLane is one place secrets are stored for. Older rows may have an empty
// env or branch, which means they apply to all of them.
type secretLane struct {
	App    string `json:"app"`
	Env    string `json:"env"`
	Branch string `json:"branch"`
	Count  int    `json:"count"`
}

func (l secretLane) label() string {
	env, branch := l.Env, l.Branch
	if env == "" {
		env = "all environments"
	}
	if branch == "" {
		branch = "all branches"
	}
	return l.App + " / " + env + " / " + branch
}

// handleSecretExport lists the lanes that have secrets (GET), or returns the
// decrypted values as .env text (POST). It is owner only. POST keeps the values
// out of caches and prefetches, and every export is in the audit log.
func (s *Server) handleSecretExport(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		lanes := []secretLane{}
		rows, err := s.db.Query(`SELECT app, env, branch, COUNT(*) FROM app_secrets GROUP BY app, env, branch ORDER BY app, env, branch`)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		defer rows.Close()
		for rows.Next() {
			var l secretLane
			if err := rows.Scan(&l.App, &l.Env, &l.Branch, &l.Count); err != nil {
				httpError(w, 500, err.Error())
				return
			}
			lanes = append(lanes, l)
		}
		if err := rows.Err(); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, lanes)

	case http.MethodPost:
		var lane *secretLane // nil exports every lane
		if err := json.NewDecoder(r.Body).Decode(&lane); err != nil && err != io.EOF {
			httpError(w, 400, "invalid json")
			return
		}
		if lane != nil && lane.App == "" {
			httpError(w, 400, "app required")
			return
		}
		text, count, err := s.exportSecrets(lane)
		if err != nil {
			httpError(w, http.StatusConflict, err.Error())
			return
		}
		if count == 0 {
			httpError(w, 404, "no secrets to export")
			return
		}
		actor := ""
		if sess := s.validateUserSession(r); sess != nil {
			actor = sess.Username
		}
		target, detail := "all apps", fmt.Sprintf("count=%d", count)
		if lane != nil {
			target, detail = lane.App, fmt.Sprintf("count=%d env=%s branch=%s", count, lane.Env, lane.Branch)
		}
		s.auditLog(actor, "secret.export", target, detail)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", `attachment; filename="relay-secrets.env"`)
		_, _ = io.WriteString(w, text)

	default:
		httpError(w, 405, "method not allowed")
	}
}

// exportSecrets fails as a whole when one value cannot be exported: a file with
// a silent gap would look like a complete copy.
func (s *Server) exportSecrets(lane *secretLane) (string, int, error) {
	query, args := `SELECT app, env, branch, key, value FROM app_secrets`, []any{}
	if lane != nil {
		query += ` WHERE app=? AND env=? AND branch=?`
		args = append(args, lane.App, lane.Env, lane.Branch)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	groups := map[secretLane][]string{}
	count := 0
	for rows.Next() {
		var l secretLane
		var key, value string
		if err := rows.Scan(&l.App, &l.Env, &l.Branch, &key, &value); err != nil {
			return "", 0, err
		}
		if value, err = s.decryptSecret(value); err != nil {
			return "", 0, fmt.Errorf("%s: secret %s: %w", l.label(), key, err)
		}
		quoted, err := quoteEnvValue(value)
		if err != nil {
			return "", 0, fmt.Errorf("%s: secret %s: %w", l.label(), key, err)
		}
		groups[l] = append(groups[l], key+"="+quoted)
		count++
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	lanes := make([]secretLane, 0, len(groups))
	for l := range groups {
		lanes = append(lanes, l)
	}
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].label() < lanes[j].label() })

	var b strings.Builder
	fmt.Fprintf(&b, "# Relay secrets, exported %s. Not encrypted.\n", time.Now().UTC().Format("2006-01-02 15:04 UTC"))
	for _, l := range lanes {
		sort.Strings(groups[l])
		fmt.Fprintf(&b, "\n# %s\n%s\n", l.label(), strings.Join(groups[l], "\n"))
	}
	return b.String(), count, nil
}

// quoteEnvValue writes a value so that parseRawSecretEnvText, and common dotenv
// readers, give the same value back.
func quoteEnvValue(value string) (string, error) {
	if value != "" && !strings.ContainsAny(value, " \t\r\n\"'`#$\\") {
		return value, nil
	}
	// Single quotes first: many readers expand $ and \ inside double quotes.
	for _, q := range []string{"'", `"`, "`"} {
		if !strings.Contains(value, q) {
			return q + value + q, nil
		}
	}
	if strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("the value has several lines and all three quote characters, which a .env file cannot hold")
	}
	return `"` + value + `"`, nil
}

// joinQuotedEnvLines returns the rest of a quoted value that continues on the
// following lines, and how many lines it took. It takes none unless the next
// line with that quote character ends with it, so stray quotes keep their old
// meaning.
func joinQuotedEnvLines(value string, following []string) (string, int) {
	if value == "" || !strings.ContainsRune("\"'`", rune(value[0])) || strings.Count(value, value[:1]) != 1 {
		return value, 0
	}
	for i, line := range following {
		if at := strings.Index(line, value[:1]); at >= 0 {
			if strings.TrimSpace(line[at+1:]) != "" {
				return value, 0
			}
			return value + "\n" + strings.Join(append(append([]string{}, following[:i]...), line[:at+1]), "\n"), i + 1
		}
	}
	return value, 0
}
