package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type coreAPIClient struct {
	cfg    clashAPIConfig
	logger *logger
	client *http.Client
}

func newCoreAPIClient(cfg clashAPIConfig, l *logger) *coreAPIClient {
	return &coreAPIClient{
		cfg:    cfg,
		logger: l,
		client: &http.Client{Transport: &http.Transport{Proxy: nil}},
	}
}

func (c *coreAPIClient) isConfigured() bool {
	return c.cfg.IsConfigured()
}

func (c *coreAPIClient) checkReady() (string, bool) {
	if !c.isConfigured() {
		return "", false
	}

	c.log("API check...")
	payload, err := c.request("GET", "/version", "", time.Second)
	if err != nil {
		c.log("API check: failed. " + err.Error())
		return "", false
	}
	c.log("API check: successful.")

	var info struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal([]byte(payload), &info)
	return strings.TrimSpace(info.Version), true
}

func (c *coreAPIClient) request(method, path, data string, timeout time.Duration) (string, error) {
	if !c.isConfigured() {
		return "", errors.New("Clash API is not configured.")
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	status, payload, err := c.do(ctx, method, path, data)
	if err != nil {
		return "", fmt.Errorf("%s %s%s after %d ms. %v", method, path, requestDataSuffix(data), elapsedMs(start), err)
	}
	if status/100 != 2 {
		return "", fmt.Errorf("%s %s%s after %d ms. HTTP %d.", method, path, requestDataSuffix(data), elapsedMs(start), status)
	}

	return string(payload), nil
}

// do performs one API request under the caller's context. Unlike request it
// returns the status code, which the delay probe needs to tell a node timeout
// (HTTP 504) from a node failure (HTTP 503) without parsing error text.
func (c *coreAPIClient) do(ctx context.Context, method, path, data string) (int, []byte, error) {
	var body io.Reader
	if data != "" {
		body = strings.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.cfg.ConnectAddress()+path, body)
	if err != nil {
		return 0, nil, err
	}
	if c.cfg.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, payload, nil
}

func (c *coreAPIClient) log(message string) {
	c.logger.log("API", message)
}

func requestDataSuffix(data string) string {
	if data == "" {
		return ""
	}
	return " " + data
}

func elapsedMs(start time.Time) int64 {
	return time.Since(start).Milliseconds()
}
