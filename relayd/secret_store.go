package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// relaySecretKeyFile holds the key that encrypts stored secrets. It lives next
// to relay.db but never inside it, so a copy of the database alone reveals
// nothing.
const relaySecretKeyFile = "relay-secret.key"

var (
	errSecretKeyMissing = errors.New("the key that encrypts stored secrets is missing: restore relay-secret.key in the data directory or set RELAY_SECRET_KEY, then restart relayd")
	errSecretUnreadable = errors.New("stored secret cannot be decrypted with the active key: restore the original relay-secret.key or RELAY_SECRET_KEY, or save the secret again")
)

// encryptedColumns lists every column written by encryptSecret.
var encryptedColumns = []struct{ table, column string }{
	{"app_secrets", "value"},
	{"app_state", "git_token"},
	{"github_connections", "token_enc"},
	{"github_projects", "webhook_secret_enc"},
	{"github_app_config", "private_key_enc"},
	{"github_app_config", "webhook_secret_enc"},
	{"station_database_credentials", "credentials"},
}

// loadRelaySecretKey resolves the encryption key: the environment, then the key
// file, then a newly generated key. A key saved in the database by an older
// release is moved to the file. No key is generated while encrypted values
// exist, because it could not read them.
func loadRelaySecretKey(db *sql.DB, dataDir, envKey string) (raw, source string, err error) {
	path := filepath.Join(dataDir, relaySecretKeyFile)
	fileKey, err := readRelaySecretKeyFile(path)
	if err != nil {
		return "", "", err
	}

	var dbKey string
	if err := db.QueryRow(`SELECT value FROM server_config WHERE key='relay_secret_key'`).Scan(&dbKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("read stored secret key: %w", err)
	}
	if dbKey = strings.TrimSpace(dbKey); dbKey != "" {
		if fileKey == "" {
			if err := writeRelaySecretKeyFile(path, dbKey); err != nil {
				return "", "", err
			}
			fileKey = dbKey
		}
		if fileKey == dbKey {
			if err := eraseDatabaseSecretKey(db); err != nil {
				return "", "", fmt.Errorf("remove secret key from the database: %w", err)
			}
		} else {
			fmt.Fprintf(os.Stderr, "secrets: relay.db holds a different key than %s; the file is used and the database copy is kept\n", path)
		}
	}

	if envKey = strings.TrimSpace(envKey); envKey != "" {
		return envKey, "env", nil
	}
	if fileKey != "" {
		return fileKey, "file", nil
	}
	encrypted, err := hasEncryptedSecretRows(db)
	if err != nil {
		return "", "", fmt.Errorf("check encrypted secrets: %w", err)
	}
	if encrypted {
		return "", "", nil
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", "", err
	}
	raw = base64.RawStdEncoding.EncodeToString(random)
	if err := writeRelaySecretKeyFile(path, raw); err != nil {
		return "", "", err
	}
	return raw, "file", nil
}

func readRelaySecretKeyFile(path string) (string, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read secret key: %w", err)
	}
	key := strings.TrimSpace(string(content))
	if key == "" {
		return "", fmt.Errorf("secret key file %s is empty: restore it from a backup, or delete it if no secrets were stored", path)
	}
	return key, nil
}

// writeRelaySecretKeyFile replaces the file atomically. CreateTemp gives it
// mode 0600.
func writeRelaySecretKeyFile(path, key string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), relaySecretKeyFile+".*")
	if err != nil {
		return fmt.Errorf("write secret key: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(key + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("write secret key: %w", err)
	}
	return nil
}

// eraseDatabaseSecretKey overwrites the freed page and truncates the WAL, so
// the key does not linger in relay.db after the row is gone.
func eraseDatabaseSecretKey(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, _ = conn.ExecContext(ctx, `PRAGMA secure_delete=ON`)
	if _, err := conn.ExecContext(ctx, `DELETE FROM server_config WHERE key='relay_secret_key'`); err != nil {
		return err
	}
	_, _ = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	_, _ = conn.ExecContext(ctx, `PRAGMA secure_delete=OFF`)
	return nil
}

func hasEncryptedSecretRows(db *sql.DB) (bool, error) {
	for _, c := range encryptedColumns {
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ` + c.table + ` WHERE ` + c.column + ` LIKE 'enc:%')`).Scan(&exists); err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

// protectStoredSecrets encrypts values that older releases stored as plain
// text. If the active key cannot read what is already encrypted it changes
// nothing, so that one database never mixes two keys.
func (s *Server) protectStoredSecrets() (converted int, err error) {
	unreadable, err := s.unreadableSecretCount()
	if err != nil {
		return 0, err
	}
	if unreadable > 0 {
		return 0, fmt.Errorf("%d value(s): %w", unreadable, errSecretUnreadable)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, c := range encryptedColumns {
		values, err := readSecretColumn(tx, c.table, c.column, `<> '' AND `+c.column+` NOT LIKE 'enc:%'`)
		if err != nil {
			return 0, err
		}
		for rowID, plain := range values {
			enc, err := s.encryptSecret(plain)
			if err != nil {
				return 0, err
			}
			if _, err := tx.Exec(`UPDATE `+c.table+` SET `+c.column+`=? WHERE rowid=?`, enc, rowID); err != nil {
				return 0, err
			}
			converted++
		}
	}
	return converted, tx.Commit()
}

func (s *Server) unreadableSecretCount() (int, error) {
	count := 0
	for _, c := range encryptedColumns {
		values, err := readSecretColumn(s.db, c.table, c.column, `LIKE 'enc:%'`)
		if err != nil {
			return 0, err
		}
		for _, value := range values {
			if _, err := s.decryptSecret(value); err != nil {
				count++
			}
		}
	}
	return count, nil
}

func readSecretColumn(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, table, column, condition string) (map[int64]string, error) {
	rows, err := q.Query(`SELECT rowid, ` + column + ` FROM ` + table + ` WHERE ` + column + ` ` + condition)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[int64]string{}
	for rows.Next() {
		var id int64
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			return nil, err
		}
		values[id] = value
	}
	return values, rows.Err()
}

func (s *Server) secretKeyCheck() doctorCheck {
	unreadable, err := s.unreadableSecretCount()
	switch {
	case err != nil:
		return doctorError("Stored secrets could not be checked", err.Error(), "Check that relay.db is readable.")
	case !s.relaySecretKeyConfigured():
		return doctorError("The secret key is missing", errSecretKeyMissing.Error(), "Restore relay-secret.key or RELAY_SECRET_KEY and restart relayd.")
	case unreadable > 0:
		return doctorError(fmt.Sprintf("%d stored secret(s) cannot be decrypted", unreadable), errSecretUnreadable.Error(), "Restore the original key, or save the affected secrets again.")
	}
	return doctorOK("Secrets are encrypted at rest")
}

// encryptSecret encrypts plaintext with AES-256-GCM. It never falls back to
// storing the plain text.
func (s *Server) encryptSecret(plaintext string) (string, error) {
	gcm, err := secretCipher(s.relaySecretKey())
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return "enc:" + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plaintext), nil)), nil
}

// decryptSecret returns values without the "enc:" prefix unchanged: they were
// stored before encryption became mandatory.
func (s *Server) decryptSecret(stored string) (string, error) {
	encoded, ok := strings.CutPrefix(stored, "enc:")
	if !ok {
		return stored, nil
	}
	gcm, err := secretCipher(s.relaySecretKey())
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) < gcm.NonceSize() {
		return "", errSecretUnreadable
	}
	plaintext, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
	if err != nil {
		return "", errSecretUnreadable
	}
	return string(plaintext), nil
}

func secretCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errSecretKeyMissing
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
