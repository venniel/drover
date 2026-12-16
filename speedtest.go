package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	delayTestURL         = "https://www.gstatic.com/generate_204"
	delayTestTimeout     = 5 * time.Second
	delayTestConcurrency = 4
	delayTestListTimeout = 3 * time.Second
)

type delayStatus string

const (
	delaySuccess delayStatus = "success"
	delayTimeout delayStatus = "timeout"
	delayFailed  delayStatus = "failed"
	delayTesting delayStatus = "testing"
)

type delayResult struct {
	Delay    int
	Status   delayStatus
	TestedAt time.Time
}

// delayCache keeps the last delay test round in memory. Results are keyed by
// proxy name, which is unique within one core instance and shared by every
// proxy group referencing that proxy.
type delayCache struct {
	mu      sync.RWMutex
	results map[string]delayResult
	round   uint64
}

func newDelayCache() *delayCache {
	return &delayCache{results: map[string]delayResult{}}
}

// reset drops every result and invalidates in-flight rounds so their late
// writes cannot repopulate the cache after a config instance switch.
func (c *delayCache) reset() {
	c.mu.Lock()
	c.round++
	c.results = map[string]delayResult{}
	c.mu.Unlock()
}

// beginRound prepares the cache for a fresh round: only the given proxies stay
// (as testing), so results of proxies removed from the config disappear.
func (c *delayCache) beginRound(nodes []string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.round++
	now := time.Now()
	results := make(map[string]delayResult, len(nodes))
	for _, name := range nodes {
		results[name] = delayResult{Status: delayTesting, TestedAt: now}
	}
	c.results = results
	return c.round
}

func (c *delayCache) setResult(round uint64, name string, delay int, status delayStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if round != c.round {
		return
	}
	c.results[name] = delayResult{Delay: delay, Status: status, TestedAt: time.Now()}
}

func (c *delayCache) labelSuffix(name string) string {
	c.mu.RLock()
	result, ok := c.results[name]
	c.mu.RUnlock()
	if !ok {
		return ""
	}

	switch result.Status {
	case delaySuccess:
		return fmt.Sprintf(" (%d ms)", result.Delay)
	case delayTimeout:
		return " (超时)"
	case delayFailed:
		return " (失败)"
	case delayTesting:
		return " (测速中)"
	}
	return ""
}

var clashGroupTypes = map[string]bool{
	"selector":    true,
	"urltest":     true,
	"fallback":    true,
	"loadbalance": true,
	"relay":       true,
}

// Outbounds that are not real proxies and cannot answer a delay probe.
var clashSpecialTypes = map[string]bool{
	"direct":     true,
	"reject":     true,
	"rejectdrop": true,
	"dns":        true,
	"block":      true,
	"pass":       true,
	"passrule":   true,
	"compatible": true,
}

type clashProxyInfo struct {
	Type string   `json:"type"`
	All  []string `json:"all"`
}

// delayCandidate is one proxy to test. Provider proxies are not listed in
// /proxies themselves, so they are identified by their provider and probed
// through the provider endpoint.
type delayCandidate struct {
	Name     string
	Provider string
}

// delayTester runs one round at a time. The round lives in its own goroutine
// so neither the Win32 menu nor the supervisor command loop blocks on HTTP.
type delayTester struct {
	cache  *delayCache
	logger *logger

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
}

func newDelayTester(cache *delayCache, l *logger) *delayTester {
	return &delayTester{cache: cache, logger: l}
}

func (t *delayTester) start(api *coreAPIClient) bool {
	if !api.isConfigured() {
		t.log("Delay test skipped: Clash API is not configured.")
		return false
	}

	ctx, cancel := context.WithCancel(context.Background())

	t.mu.Lock()
	if t.running {
		t.mu.Unlock()
		cancel()
		t.log("Delay test ignored: a round is already running.")
		return false
	}
	t.running = true
	t.cancel = cancel
	t.mu.Unlock()

	go t.run(ctx, api)
	return true
}

func (t *delayTester) isRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.running
}

// cancelRound aborts an in-flight round, for example on program exit or when
// the core restarts. The cache is left untouched; callers reset it separately.
func (t *delayTester) cancelRound() {
	t.mu.Lock()
	cancel := t.cancel
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (t *delayTester) run(ctx context.Context, api *coreAPIClient) {
	defer func() {
		t.mu.Lock()
		t.running = false
		t.cancel = nil
		t.mu.Unlock()
	}()

	candidates, err := queryDelayCandidates(ctx, api)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		// Leave the previous results in place: a dead API must not turn
		// every proxy into a timeout.
		t.log("Delay test aborted: " + err.Error())
		return
	}
	if len(candidates) == 0 {
		t.log("Delay test: no proxy nodes found.")
		return
	}

	names := make([]string, len(candidates))
	for i, candidate := range candidates {
		names[i] = candidate.Name
	}
	round := t.cache.beginRound(names)
	t.log(fmt.Sprintf("Delay test started for %d node(s).", len(candidates)))

	sem := make(chan struct{}, delayTestConcurrency)
	var wg sync.WaitGroup
	for _, candidate := range candidates {
		wg.Add(1)
		go func(candidate delayCandidate) {
			defer wg.Done()

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			probeCtx, probeCancel := context.WithTimeout(ctx, delayTestTimeout)
			delay, status, err := probeDelay(probeCtx, api, candidate)
			probeCancel()

			if ctx.Err() != nil {
				return
			}
			if err != nil {
				t.log(fmt.Sprintf("Delay %q: %s", candidate.Name, err.Error()))
			}
			t.cache.setResult(round, candidate.Name, delay, status)
		}(candidate)
	}
	wg.Wait()

	if ctx.Err() == nil {
		t.log("Delay test finished.")
	}
}

// queryDelayCandidates merges the members of every proxy group, drops nested
// groups and special outbounds, and returns each real proxy once. Members
// missing from /proxies come from a proxy provider and carry its name.
func queryDelayCandidates(ctx context.Context, api *coreAPIClient) ([]delayCandidate, error) {
	if !api.isConfigured() {
		return nil, errors.New("Clash API is not configured.")
	}

	ctx, cancel := context.WithTimeout(ctx, delayTestListTimeout)
	defer cancel()

	status, payload, err := api.do(ctx, "GET", "/proxies", "")
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("GET /proxies: HTTP %d", status)
	}

	var resp struct {
		Proxies map[string]clashProxyInfo `json:"proxies"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, fmt.Errorf("GET /proxies: invalid response. %v", err)
	}

	groups := make([]string, 0, len(resp.Proxies))
	for name, info := range resp.Proxies {
		if clashGroupTypes[strings.ToLower(info.Type)] {
			groups = append(groups, name)
		}
	}
	sort.Strings(groups)

	seen := make(map[string]bool)
	var staticNames []string
	var providerNames []string
	for _, group := range groups {
		for _, member := range resp.Proxies[group].All {
			if seen[member] {
				continue
			}
			seen[member] = true

			info, known := resp.Proxies[member]
			if !known {
				providerNames = append(providerNames, member)
				continue
			}
			kind := strings.ToLower(info.Type)
			if clashGroupTypes[kind] || clashSpecialTypes[kind] {
				continue
			}
			staticNames = append(staticNames, member)
		}
	}

	candidates := make([]delayCandidate, 0, len(staticNames)+len(providerNames))
	for _, name := range staticNames {
		candidates = append(candidates, delayCandidate{Name: name})
	}

	if len(providerNames) > 0 {
		providerOf, err := queryProxyProviders(ctx, api)
		if err != nil {
			return nil, err
		}
		for _, name := range providerNames {
			provider, ok := providerOf[name]
			if !ok {
				// Referenced by a group but not loaded from any provider.
				continue
			}
			candidates = append(candidates, delayCandidate{Name: name, Provider: provider})
		}
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	return candidates, nil
}

// queryProxyProviders maps every provider proxy name to its provider name.
func queryProxyProviders(ctx context.Context, api *coreAPIClient) (map[string]string, error) {
	status, payload, err := api.do(ctx, "GET", "/providers/proxies", "")
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("GET /providers/proxies: HTTP %d", status)
	}

	var resp struct {
		Providers map[string]struct {
			Proxies []struct {
				Name string `json:"name"`
			} `json:"proxies"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, fmt.Errorf("GET /providers/proxies: invalid response. %v", err)
	}

	names := make([]string, 0, len(resp.Providers))
	for name := range resp.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	providerOf := make(map[string]string)
	for _, provider := range names {
		for _, proxy := range resp.Providers[provider].Proxies {
			if proxy.Name == "" {
				continue
			}
			if _, exists := providerOf[proxy.Name]; !exists {
				providerOf[proxy.Name] = provider
			}
		}
	}
	return providerOf, nil
}

func probeDelay(ctx context.Context, api *coreAPIClient, node delayCandidate) (int, delayStatus, error) {
	query := url.Values{}
	query.Set("url", delayTestURL)
	query.Set("timeout", strconv.Itoa(int(delayTestTimeout/time.Millisecond)))

	var path string
	if node.Provider != "" {
		path = "/providers/proxies/" + url.PathEscape(node.Provider) + "/" +
			url.PathEscape(node.Name) + "/healthcheck?" + query.Encode()
	} else {
		path = "/proxies/" + url.PathEscape(node.Name) + "/delay?" + query.Encode()
	}

	status, payload, err := api.do(ctx, "GET", path, "")
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return 0, delayTimeout, err
		}
		return 0, delayFailed, err
	}

	switch {
	case status/100 == 2:
		var info struct {
			Delay int `json:"delay"`
		}
		if err := json.Unmarshal(payload, &info); err != nil {
			return 0, delayFailed, fmt.Errorf("invalid delay response. %v", err)
		}
		if info.Delay < 0 {
			return 0, delayFailed, fmt.Errorf("invalid delay value %d", info.Delay)
		}
		return info.Delay, delaySuccess, nil
	case status == http.StatusGatewayTimeout:
		return 0, delayTimeout, nil
	default:
		return 0, delayFailed, fmt.Errorf("HTTP %d", status)
	}
}

func (t *delayTester) log(message string) {
	t.logger.log("SpeedTest", message)
}
