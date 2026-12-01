// Package pebbleapi provides the shared typed HTTP client, context discovery,
// and unified policy guard used by both Pebble's MCP server and CLI commands.
package pebbleapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"bot-hub/internal/config"
)

// Client talks to a running Pebble HTTP server on behalf of a bot or operator.
type Client struct {
	hubURL     string
	selfBotID  string
	configPath string
	httpClient *http.Client
	policy     Policy
	hop         int
	taskID      string
	taskKind    string
	deviceID    string
	rippleID    string
	rippleAlias string

	mu          sync.Mutex
	cachedToken string
}

// NewClient constructs a Pebble Hub API client, resolving unset fields from
// environment variables and defaults (without scanning workspace files).
func NewClient(opts Options) *Client {
	return newClientResolved(ResolveOptions(opts, ""))
}

// NewClientFromWorkspace constructs a Pebble Hub API client using full
// precedence: flags > PEBBLE_* env > .pebble/context.json > legacy MCP configs.
func NewClientFromWorkspace(explicit Options, cwd string) *Client {
	return newClientResolved(ResolveOptions(explicit, cwd))
}

func newClientResolved(resolved Options) *Client {
	canApprove := false
	if resolved.CoordinatorCanApprove != nil {
		canApprove = *resolved.CoordinatorCanApprove
	}
	hop := 0
	if resolved.Hop != nil {
		hop = *resolved.Hop
	}
	return &Client{
		hubURL:     resolved.HubURL,
		selfBotID:  resolved.BotID,
		configPath: resolved.ConfigPath,
		httpClient: &http.Client{Timeout: 10 * time.Minute},
		policy: Policy{
			Role:                  resolved.Role,
			CoordinatorCanApprove: canApprove,
			SelfBotID:             resolved.BotID,
		},
		hop:         hop,
		taskID:      resolved.TaskID,
		taskKind:    resolved.TaskKind,
		deviceID:    resolved.DeviceID,
		rippleID:    resolved.RippleID,
		rippleAlias: resolved.RippleAlias,
		cachedToken: resolved.Token,
	}
}

func (c *Client) HubURL() string      { return c.hubURL }
func (c *Client) SelfBotID() string   { return c.selfBotID }
func (c *Client) ConfigPath() string  { return c.configPath }
func (c *Client) Policy() Policy      { return c.policy }
func (c *Client) Hop() int            { return c.hop }
func (c *Client) TaskID() string      { return c.taskID }
func (c *Client) TaskKind() string    { return c.taskKind }
func (c *Client) DeviceID() string    { return c.deviceID }
func (c *Client) RippleID() string    { return c.rippleID }
func (c *Client) RippleAlias() string { return c.rippleAlias }

// IsSubBotSession reports whether this client is executing inside an interactive
// sub-bot session (worker, Ripple member, or desktop task) rather than a parent
// main bot or scheduled routine.
func (c *Client) IsSubBotSession() bool {
	if c.taskID == "" {
		return false
	}
	return !strings.EqualFold(c.taskKind, "routine")
}

// Check enforces the client's unified Policy for cap.
func (c *Client) Check(cap Capability, actionLabel string) error {
	return c.policy.Check(cap, actionLabel)
}

// ResolveBotID returns explicit when non-empty, otherwise the client's SelfBotID.
func (c *Client) ResolveBotID(explicit string) string {
	if id := strings.TrimSpace(explicit); id != "" {
		return id
	}
	return c.selfBotID
}

func (c *Client) token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cachedToken == "" && c.configPath != "" {
		c.cachedToken = config.ReadAPIToken(c.configPath)
	}
	return c.cachedToken
}

// DoJSON sends a JSON HTTP request to path on the configured Hub, retrying
// once with a refreshed config apiToken on HTTP 401.
func (c *Client) DoJSON(ctx context.Context, method, path string, payload any) ([]byte, error) {
	var rawBody []byte
	if payload != nil {
		var err error
		rawBody, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}

	doOnce := func(tok string) (int, []byte, error) {
		var bodyReader io.Reader
		if rawBody != nil {
			bodyReader = bytes.NewReader(rawBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.hubURL+path, bodyReader)
		if err != nil {
			return 0, nil, err
		}
		if rawBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("pebble API unreachable at %s (is `pebble serve` running?): %w", c.hubURL, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, b, err
	}

	tok := c.token()
	code, b, err := doOnce(tok)
	if err != nil {
		return nil, err
	}
	if code == http.StatusUnauthorized && c.configPath != "" {
		if fresh := config.ReadAPIToken(c.configPath); fresh != "" && fresh != tok {
			c.mu.Lock()
			c.cachedToken = fresh
			c.mu.Unlock()
			code, b, err = doOnce(fresh)
			if err != nil {
				return nil, err
			}
		}
	}
	if code >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &errObj) == nil && errObj.Error != "" {
			return nil, fmt.Errorf("%s", errObj.Error)
		}
		return nil, fmt.Errorf("HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	return b, nil
}

// AppendValidateDryRunQuery appends validate=1 and/or dryRun=1 query parameters.
func AppendValidateDryRunQuery(path string, validate, dryRun bool) string {
	q := url.Values{}
	if validate {
		q.Set("validate", "1")
	}
	if dryRun {
		q.Set("dryRun", "1")
	}
	if enc := q.Encode(); enc != "" {
		return path + "?" + enc
	}
	return path
}

// PrettyJSON indents raw JSON bytes, returning raw as a string if invalid JSON.
func PrettyJSON(raw []byte) string {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return string(raw)
	}
	return buf.String()
}
