package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

// OpenStackClient is an OpenStack (Keystone/Nova/Neutron/Glance/Cinder)
// drydock using hand-rolled REST calls — no gophercloud dependency,
// keeping CGO_ENABLED=0 builds. Authentication is a Keystone v3
// password token scoped to a project; service endpoints come from
// the token's catalog (region-filtered when configured).
type OpenStackClient struct {
	authURL            string
	username           string
	password           string
	projectName        string
	userDomain         string
	projectDomain      string
	region             string
	httpClient         *http.Client
	additional         map[string]string
	operationTimeout   time.Duration
	ipLookupTimeout    time.Duration
	ipPollInterval     time.Duration
	serverPollInterval time.Duration

	mu              sync.Mutex
	token           string
	tokenExpiry     time.Time
	endpointNova    string
	endpointNeutron string
	endpointGlance  string
	endpointCinder  string
}

func (c *OpenStackClient) Init(config model.PluginConfig) error {
	c.authURL = strings.TrimRight(strings.TrimSpace(config.Conn["authURL"]), "/")
	if c.authURL == "" {
		c.authURL = defaultAuthURL
	}
	parsed, err := url.ParseRequestURI(c.authURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid 'authURL' %q: must be a valid http or https URL", c.authURL)
	}
	c.username = strings.TrimSpace(config.Conn["username"])
	c.password = config.Conn["password"]
	if c.username == "" || c.password == "" {
		return fmt.Errorf("missing 'username'/'password' in connection config")
	}
	c.projectName = strings.TrimSpace(config.Conn["projectName"])
	c.userDomain = strings.TrimSpace(config.Conn["userDomainName"])
	if c.userDomain == "" {
		c.userDomain = defaultDomainName
	}
	c.projectDomain = strings.TrimSpace(config.Conn["projectDomainName"])
	if c.projectDomain == "" {
		c.projectDomain = defaultDomainName
	}
	c.region = strings.TrimSpace(config.Conn["region"])
	c.additional = config.Additional
	c.operationTimeout = secondsSetting(config.Settings, "operationTimeoutSeconds", defaultOperationTimeout)
	c.ipLookupTimeout = secondsSetting(config.Settings, "ipLookupTimeoutSeconds", defaultIPLookupTimeout)
	c.ipPollInterval = secondsSetting(config.Settings, "ipPollIntervalSeconds", defaultIPPollInterval)
	c.serverPollInterval = defaultServerPollInterval
	c.httpClient = &http.Client{Timeout: c.operationTimeout}
	return nil
}

// secondsSetting parses an integer-seconds plugin setting, falling
// back (with a warning) when unset, non-numeric, or non-positive.
func secondsSetting(settings map[string]string, key string, fallback time.Duration) time.Duration {
	raw, ok := settings[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	secs, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || secs <= 0 {
		slog.Warn("ignoring invalid plugin setting value, using default",
			"key", key, "value", raw, "default", fallback.String())
		return fallback
	}
	return time.Duration(secs) * time.Second
}

func (c *OpenStackClient) opTimeout() time.Duration {
	if c.operationTimeout > 0 {
		return c.operationTimeout
	}
	return defaultOperationTimeout
}

func (c *OpenStackClient) ipTimeout() time.Duration {
	if c.ipLookupTimeout > 0 {
		return c.ipLookupTimeout
	}
	return defaultIPLookupTimeout
}

func (c *OpenStackClient) pollInterval() time.Duration {
	if c.ipPollInterval > 0 {
		return c.ipPollInterval
	}
	return defaultIPPollInterval
}

func (c *OpenStackClient) serverPoll() time.Duration {
	if c.serverPollInterval > 0 {
		return c.serverPollInterval
	}
	return defaultServerPollInterval
}

// --- Keystone authentication + service catalog ---

type keystoneTokenResponse struct {
	Token struct {
		ExpiresAt string `json:"expires_at"`
		Catalog   []struct {
			Type      string `json:"type"`
			Endpoints []struct {
				Interface string `json:"interface"`
				Region    string `json:"region"`
				URL       string `json:"url"`
			} `json:"endpoints"`
		} `json:"catalog"`
	} `json:"token"`
}

// authenticate fetches (or refreshes) the Keystone token and resolves
// service endpoints from the catalog. Safe for concurrent use.
func (c *OpenStackClient) authenticate(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.tokenExpiry) > time.Minute {
		return c.token, nil
	}
	project := c.projectName
	if project == "" {
		project = c.username
	}
	body := map[string]any{
		"auth": map[string]any{
			"identity": map[string]any{
				"methods": []string{"password"},
				"password": map[string]any{
					"user": map[string]any{
						"name":     c.username,
						"domain":   map[string]any{"name": c.userDomain},
						"password": c.password,
					},
				},
			},
			"scope": map[string]any{
				"project": map[string]any{
					"name":   project,
					"domain": map[string]any{"name": c.projectDomain},
				},
			},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("marshal auth request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authURL+"/auth/tokens", bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("build auth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("POST /auth/tokens: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("keystone auth: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	token := resp.Header.Get("X-Subject-Token")
	if token == "" {
		return "", fmt.Errorf("keystone auth: missing X-Subject-Token header")
	}
	var parsed keystoneTokenResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	c.token = token
	if exp, perr := time.Parse(time.RFC3339, parsed.Token.ExpiresAt); perr == nil {
		c.tokenExpiry = exp
	} else {
		c.tokenExpiry = time.Now().Add(30 * time.Minute)
	}
	c.endpointNova, c.endpointNeutron, c.endpointGlance, c.endpointCinder = c.resolveEndpoints(parsed)
	return token, nil
}

// resolveEndpoints picks catalog endpoints (public interface
// preferred, region-filtered when configured) with port fallbacks
// derived from the auth URL host when a service is missing.
func (c *OpenStackClient) resolveEndpoints(parsed keystoneTokenResponse) (nova, neutron, glance, cinder string) {
	pick := func(types ...string) string {
		for _, svc := range parsed.Token.Catalog {
			match := false
			for _, t := range types {
				if svc.Type == t {
					match = true
					break
				}
			}
			if !match {
				continue
			}
			var fallback string
			for _, ep := range svc.Endpoints {
				if c.region != "" && ep.Region != c.region {
					continue
				}
				if ep.Interface == "public" {
					return strings.TrimRight(ep.URL, "/")
				}
				if fallback == "" {
					fallback = strings.TrimRight(ep.URL, "/")
				}
			}
			if fallback != "" {
				return fallback
			}
		}
		return ""
	}
	nova = pick("compute")
	neutron = pick("network")
	glance = pick("image")
	cinder = pick("volumev3", "volumev2", "volume")
	if cinder == "" {
		cinder = pick("volumev2", "volume")
	}
	// Port fallbacks on the Keystone host when the catalog is absent.
	if u, err := url.Parse(c.authURL); err == nil {
		derived := func(port string) string {
			host := u.Hostname()
			return u.Scheme + "://" + host + ":" + port
		}
		if nova == "" {
			nova = derived("8774")
		}
		if neutron == "" {
			neutron = derived("9696")
		}
		if glance == "" {
			glance = derived("9292")
		}
		if cinder == "" {
			cinder = derived("8776")
		}
	}
	return nova, neutron, glance, cinder
}

func (c *OpenStackClient) invalidateToken() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = ""
}

// endpoints returns the cached service endpoints, authenticating first.
func (c *OpenStackClient) endpoints(ctx context.Context) error {
	if _, err := c.authenticate(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endpointNova == "" || c.endpointNeutron == "" {
		return fmt.Errorf("keystone catalog missing compute/network endpoints")
	}
	return nil
}

func (c *OpenStackClient) serviceURL(service string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch service {
	case "neutron":
		return c.endpointNeutron
	case "glance":
		return c.endpointGlance
	case "cinder":
		return c.endpointCinder
	default:
		return c.endpointNova
	}
}

// doJSON performs one authenticated OpenStack API call against the
// given service base URL. On HTTP 401 it re-authenticates once and
// retries. Error bodies surface status + trimmed body text.
func (c *OpenStackClient) doJSON(ctx context.Context, base, method, path string, body any, out any) error {
	var raw []byte
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		raw = data
	}
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.authenticate(ctx)
		if err != nil {
			return err
		}
		var reader io.Reader
		if raw != nil {
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("X-Auth-Token", token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.invalidateToken()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, openStackErrorMessage(respBody))
		}
		if out != nil && len(respBody) > 0 {
			if err := json.Unmarshal(respBody, out); err != nil {
				return fmt.Errorf("decode %s %s response: %w", method, path, err)
			}
		}
		return nil
	}
	return fmt.Errorf("%s %s: unauthorized after re-authentication", method, path)
}

func openStackErrorMessage(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return strings.TrimSpace(string(body))
}
