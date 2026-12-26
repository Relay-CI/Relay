package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// notificationRetryDelays are the waits before each delivery attempt.
var notificationRetryDelays = []time.Duration{0, 2 * time.Second, 10 * time.Second}

// notificationSigningSecret is derived per lane, and differs from the lane's
// GitHub webhook secret: whoever receives notifications must not be able to
// trigger deploys.
func (s *Server) notificationSigningSecret(app string, env DeployEnv, branch string) string {
	key := s.relaySecretKey()
	if len(key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, "relay-notification\x00"+app+"\x00"+string(env)+"\x00"+branch)
	return hex.EncodeToString(mac.Sum(nil))
}

// notifyLane posts an event to the lane's webhooks in the background. Slack and
// Discord get the text in their own format, other receivers get the payload.
func (s *Server) notifyLane(st *AppState, event, text string, payload map[string]any) {
	webhooks := notificationWebhookList(st.NotificationWebhooks)
	if len(webhooks) == 0 {
		return
	}
	payload["event"] = event
	payload["text"] = text
	body, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "notification webhook: %v\n", err)
		return
	}
	secret := s.notificationSigningSecret(st.App, st.Env, st.Branch)
	client := notificationWebhookClient()
	for _, endpoint := range webhooks {
		go func() {
			if err := deliverNotification(client, endpoint, event, text, body, secret); err != nil {
				fmt.Fprintf(os.Stderr, "notification webhook: %s to %s: %v\n", event, notificationHost(endpoint), err)
			}
		}()
	}
}

func deliverNotification(client *http.Client, endpoint, event, text string, body []byte, secret string) error {
	chat := chatNotificationBody(endpoint, text)
	if chat != nil {
		body = chat
	}
	deliveryID := newID()
	var lastErr error
	for _, delay := range notificationRetryDelays {
		time.Sleep(delay)
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("invalid URL")
		}
		req.Header.Set("Content-Type", "application/json")
		if chat == nil {
			timestamp := strconv.FormatInt(time.Now().Unix(), 10)
			req.Header.Set("X-Relay-Event", event)
			req.Header.Set("X-Relay-Delivery", deliveryID)
			req.Header.Set("X-Relay-Timestamp", timestamp)
			if secret != "" {
				req.Header.Set("X-Relay-Signature-256", signNotification(secret, timestamp, body))
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			// A url.Error repeats the URL, which is a credential for chat webhooks.
			if wrapped, ok := err.(*url.Error); ok {
				err = wrapped.Err
			}
			lastErr = err
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if resp.StatusCode < 400 {
			return nil
		}
		lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
			return lastErr // the receiver rejected it; sending it again cannot help
		}
	}
	return fmt.Errorf("gave up after %d attempts: %w", len(notificationRetryDelays), lastErr)
}

func signNotification(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, timestamp+".")
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func notificationHost(endpoint string) string {
	if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return "invalid URL"
}

// chatNotificationBody returns nil for receivers that take Relay's payload.
// Commit messages come from outside, so they must not mention a whole channel.
func chatNotificationBody(endpoint, text string) []byte {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil
	}
	var message map[string]any
	switch host := strings.ToLower(parsed.Hostname()); {
	case host == "hooks.slack.com":
		message = map[string]any{"text": strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)}
	case (host == "discord.com" || host == "discordapp.com" || strings.HasSuffix(host, ".discord.com")) &&
		strings.HasPrefix(parsed.Path, "/api/") && !strings.HasSuffix(parsed.Path, "/slack") && !strings.HasSuffix(parsed.Path, "/github"):
		if runes := []rune(text); len(runes) > 1900 {
			text = string(runes[:1900]) + "…"
		}
		message = map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}}
	default:
		return nil
	}
	body, _ := json.Marshal(message)
	return body
}

func deployNotificationText(d *Deploy) string {
	verb := "updated"
	switch d.Status {
	case StatusQueued:
		verb = "queued"
	case StatusRunning:
		verb = "started"
	case StatusSuccess:
		verb = "succeeded"
	case StatusFailed:
		verb = "failed"
	}
	text := fmt.Sprintf("%s #%d %s (%s, %s)", d.App, d.BuildNumber, verb, d.Env, d.Branch)
	if d.CommitMessage != "" {
		text += "\n" + d.CommitMessage
	}
	if d.Status == StatusFailed && d.Error != "" {
		text += "\nError: " + d.Error
	}
	if d.Status == StatusSuccess && d.PreviewURL != "" {
		text += "\n" + d.PreviewURL
	}
	return text
}
