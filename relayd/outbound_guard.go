package main

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// Notification webhook URLs are set by anyone who can edit a lane, and relayd
// sends the requests from the server itself. Left unrestricted, that lets a
// lane editor reach loopback services, the cloud metadata endpoint and other
// hosts on the private network. Operators who really do post to an internal
// receiver can opt out with RELAY_ALLOW_PRIVATE_WEBHOOKS=true.
func privateWebhooksAllowed() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("RELAY_ALLOW_PRIVATE_WEBHOOKS")))
	return v == "true" || v == "1"
}

var nonPublicNetworks = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",       // "this network"
		"100.64.0.0/10",   // carrier-grade NAT
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"240.0.0.0/4",     // reserved, includes broadcast
		"64:ff9b::/96",    // NAT64, maps onto IPv4 space
		"2001:db8::/32",   // documentation
	}
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		if _, network, err := net.ParseCIDR(cidr); err == nil {
			out = append(out, network)
		}
	}
	return out
}()

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, network := range nonPublicNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

// validateNotificationWebhooks rejects entries that can be recognised as
// unusable when the lane is saved. Hostnames are checked again at connect
// time, after DNS resolution, by notificationWebhookClient.
func validateNotificationWebhooks(value string) error {
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parsed, err := url.Parse(line)
		if err != nil || parsed.Host == "" {
			return fmt.Errorf("notification_webhooks: %q is not a valid URL", line)
		}
		if scheme := strings.ToLower(parsed.Scheme); scheme != "http" && scheme != "https" {
			return fmt.Errorf("notification_webhooks: %q must use http or https", line)
		}
		if privateWebhooksAllowed() {
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			return fmt.Errorf("notification_webhooks: %q points at this server; set RELAY_ALLOW_PRIVATE_WEBHOOKS=true to allow internal receivers", line)
		}
		if ip := net.ParseIP(host); ip != nil && !isPublicIP(ip) {
			return fmt.Errorf("notification_webhooks: %q is a private or reserved address; set RELAY_ALLOW_PRIVATE_WEBHOOKS=true to allow internal receivers", line)
		}
	}
	return nil
}

// notificationWebhookClient returns the client used to deliver notification
// webhooks. The address check runs in the dialer, on the IP actually being
// connected to, so it also covers redirects and hostnames that resolve to an
// internal address.
func notificationWebhookClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		DisableKeepAlives:     true,
	}
	if privateWebhooksAllowed() {
		transport.Proxy = http.ProxyFromEnvironment
	} else {
		// No proxy: a proxy would make every connection look like it goes to
		// the proxy's address and hide the real destination from the check.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if !isPublicIP(net.ParseIP(host)) {
				return fmt.Errorf("refusing to connect to non-public address %s", host)
			}
			return nil
		}
	}
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}
