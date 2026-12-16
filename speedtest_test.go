package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestAPIClient(t *testing.T, handler http.HandlerFunc) *coreAPIClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := clashAPIConfig{
		ExternalController: strings.TrimPrefix(server.URL, "http://"),
		Secret:             "test-secret",
	}
	return newCoreAPIClient(cfg, &logger{})
}

func proxiesFixture() map[string]any {
	return map[string]any{
		"GLOBAL": map[string]any{
			"type": "Selector",
			"all": []string{
				"DIRECT", "REJECT", "REJECT-DROP", "PASS", "PASS-RULE", "COMPATIBLE",
				"香港自动", "嵌套组", "香港节点 01", "日本节点 01",
			},
		},
		"香港自动":        map[string]any{"type": "Selector", "all": []string{"香港节点 01", "香港节点 02"}},
		"日本自动":        map[string]any{"type": "URLTest", "all": []string{"日本节点 01", "香港节点 01"}},
		"故障转移":        map[string]any{"type": "Fallback", "all": []string{"日本节点 01"}},
		"负载均衡":        map[string]any{"type": "LoadBalance", "all": []string{"香港节点 02"}},
		"嵌套组":         map[string]any{"type": "Relay", "all": []string{"香港节点 02"}},
		"香港节点 01":     map[string]any{"type": "Socks5"},
		"香港节点 02":     map[string]any{"type": "Trojan"},
		"DIRECT":      map[string]any{"type": "Direct"},
		"REJECT":      map[string]any{"type": "Reject"},
		"REJECT-DROP": map[string]any{"type": "RejectDrop"},
		"PASS":        map[string]any{"type": "Pass"},
		"PASS-RULE":   map[string]any{"type": "PassRule"},
		"COMPATIBLE":  map[string]any{"type": "Compatible"},
	}
}

func providersFixture() map[string]any {
	return map[string]any{
		"机场": map[string]any{
			"proxies": []map[string]any{{"name": "日本节点 01", "type": "VLESS"}},
		},
		"default": map[string]any{
			"proxies": []map[string]any{{"name": "DIRECT"}, {"name": "REJECT"}},
		},
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func writeProxies(t *testing.T, w http.ResponseWriter, proxies map[string]any) {
	t.Helper()
	writeJSON(t, w, map[string]any{"proxies": proxies})
}

func assertSecret(t *testing.T, r *http.Request) bool {
	t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer test-secret" {
		t.Errorf("Authorization = %q", got)
		return false
	}
	return true
}

func waitIdle(t *testing.T, tester *delayTester) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for tester.isRunning() {
		if time.Now().After(deadline) {
			t.Fatal("delay test did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestQueryDelayCandidates(t *testing.T) {
	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !assertSecret(t, r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/proxies":
			writeProxies(t, w, proxiesFixture())
		case "/providers/proxies":
			writeJSON(t, w, map[string]any{"providers": providersFixture()})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	candidates, err := queryDelayCandidates(context.Background(), client)
	if err != nil {
		t.Fatalf("queryDelayCandidates: %v", err)
	}

	want := []delayCandidate{
		{Name: "日本节点 01", Provider: "机场"},
		{Name: "香港节点 01"},
		{Name: "香港节点 02"},
	}
	if !reflect.DeepEqual(candidates, want) {
		t.Errorf("candidates = %v, want %v", candidates, want)
	}
}

func TestDelayTestRoundSharesResults(t *testing.T) {
	var mu sync.Mutex
	probes := map[string]int{}
	var maxActive, active int32

	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxies":
			writeProxies(t, w, proxiesFixture())
			return
		case "/providers/proxies":
			writeJSON(t, w, map[string]any{"providers": providersFixture()})
			return
		}
		if !assertSecret(t, r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("url"); got != delayTestURL {
			t.Errorf("delay url = %q", got)
		}
		if got := r.URL.Query().Get("timeout"); got != "5000" {
			t.Errorf("timeout = %q", got)
		}

		var name, provider string
		switch {
		case strings.HasSuffix(r.URL.Path, "/healthcheck"):
			trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/providers/proxies/"), "/healthcheck")
			provider, name, _ = strings.Cut(trimmed, "/")
		case strings.HasSuffix(r.URL.Path, "/delay"):
			name = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/proxies/"), "/delay")
		}

		mu.Lock()
		probes[name]++
		mu.Unlock()

		now := atomic.AddInt32(&active, 1)
		for {
			old := atomic.LoadInt32(&maxActive)
			if now <= old || atomic.CompareAndSwapInt32(&maxActive, old, now) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		atomic.AddInt32(&active, -1)

		switch name {
		case "香港节点 02":
			w.WriteHeader(http.StatusGatewayTimeout)
		case "日本节点 01":
			if provider != "机场" {
				t.Errorf("provider = %q, want 机场", provider)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"delay":125}`))
		}
	})

	cache := newDelayCache()
	tester := newDelayTester(cache, &logger{})
	tester.run(context.Background(), client)
	waitIdle(t, tester)

	cases := map[string]string{
		"香港节点 01": " (125 ms)",
		"香港节点 02": " (超时)",
		"日本节点 01": " (失败)",
	}
	for name, want := range cases {
		if got := cache.labelSuffix(name); got != want {
			t.Errorf("labelSuffix(%q) = %q, want %q", name, got, want)
		}
		if probes[name] != 1 {
			t.Errorf("%q probed %d times, want 1", name, probes[name])
		}
	}
	if maxActive > delayTestConcurrency {
		t.Errorf("max concurrent probes = %d, limit %d", maxActive, delayTestConcurrency)
	}
}

func TestDelayTestAPIFailureKeepsOldResults(t *testing.T) {
	cache := newDelayCache()
	oldRound := cache.beginRound([]string{"旧节点"})
	cache.setResult(oldRound, "旧节点", 88, delaySuccess)

	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	tester := newDelayTester(cache, &logger{})
	tester.run(context.Background(), client)

	if got := cache.labelSuffix("旧节点"); got != " (88 ms)" {
		t.Errorf("old result lost after API failure: %q", got)
	}
}

func TestDelayTestProviderFailureKeepsOldResults(t *testing.T) {
	cache := newDelayCache()
	oldRound := cache.beginRound([]string{"旧节点"})
	cache.setResult(oldRound, "旧节点", 88, delaySuccess)

	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxies" {
			writeProxies(t, w, proxiesFixture())
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})

	tester := newDelayTester(cache, &logger{})
	tester.run(context.Background(), client)

	if got := cache.labelSuffix("旧节点"); got != " (88 ms)" {
		t.Errorf("old result lost after provider failure: %q", got)
	}
}

func TestDelayTestSingleRound(t *testing.T) {
	release := make(chan struct{})

	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxies" {
			<-release
			writeProxies(t, w, proxiesFixture())
			return
		}
		if r.URL.Path == "/providers/proxies" {
			writeJSON(t, w, map[string]any{"providers": providersFixture()})
			return
		}
		_, _ = w.Write([]byte(`{"delay":10}`))
	})

	tester := newDelayTester(newDelayCache(), &logger{})
	if !tester.start(client) {
		t.Fatal("first start was rejected")
	}
	if tester.start(client) {
		t.Fatal("second start was accepted while a round was running")
	}

	close(release)
	waitIdle(t, tester)
}

func TestDelayTestCancelStopsWrites(t *testing.T) {
	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxies":
			writeProxies(t, w, proxiesFixture())
		case "/providers/proxies":
			writeJSON(t, w, map[string]any{"providers": providersFixture()})
		default:
			<-r.Context().Done()
		}
	})

	cache := newDelayCache()
	tester := newDelayTester(cache, &logger{})
	if !tester.start(client) {
		t.Fatal("start was rejected")
	}

	time.Sleep(20 * time.Millisecond)
	tester.cancelRound()
	waitIdle(t, tester)

	for _, name := range []string{"日本节点 01", "香港节点 01", "香港节点 02"} {
		if got := cache.labelSuffix(name); got != " (测速中)" {
			t.Errorf("labelSuffix(%q) = %q after cancel, want testing state", name, got)
		}
	}
}

func TestDelayCacheResetDropsLateWrites(t *testing.T) {
	cache := newDelayCache()
	round := cache.beginRound([]string{"A"})
	cache.setResult(round, "A", 42, delaySuccess)

	cache.reset()
	cache.setResult(round, "A", 42, delaySuccess)

	if got := cache.labelSuffix("A"); got != "" {
		t.Errorf("late write survived reset: %q", got)
	}
}

func TestDelayCacheRemovedNodesDisappear(t *testing.T) {
	cache := newDelayCache()
	round := cache.beginRound([]string{"A", "B"})
	cache.setResult(round, "A", 10, delaySuccess)

	cache.beginRound([]string{"B"})

	if got := cache.labelSuffix("A"); got != "" {
		t.Errorf("removed node still cached: %q", got)
	}
	if got := cache.labelSuffix("B"); got != " (测速中)" {
		t.Errorf("kept node = %q, want testing", got)
	}
}

func TestProbeDelayEscapesName(t *testing.T) {
	const name = "节点/一 号?a=b"
	const provider = "机场/主"
	uriCh := make(chan string, 2)

	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		uriCh <- r.RequestURI
		if !assertSecret(t, r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"delay":42}`))
	})

	delay, status, err := probeDelay(context.Background(), client, delayCandidate{Name: name})
	if err != nil || status != delaySuccess || delay != 42 {
		t.Fatalf("probeDelay static = %d, %q, %v", delay, status, err)
	}

	escaped := url.PathEscape(name)
	requestURI := <-uriCh
	if !strings.HasPrefix(requestURI, "/proxies/"+escaped+"/delay?") {
		t.Errorf("unexpected static request URI %q", requestURI)
	}

	delay, status, err = probeDelay(context.Background(), client, delayCandidate{Name: name, Provider: provider})
	if err != nil || status != delaySuccess || delay != 42 {
		t.Fatalf("probeDelay provider = %d, %q, %v", delay, status, err)
	}

	requestURI = <-uriCh
	wantPrefix := "/providers/proxies/" + url.PathEscape(provider) + "/" + escaped + "/healthcheck?"
	if !strings.HasPrefix(requestURI, wantPrefix) {
		t.Errorf("unexpected provider request URI %q, want prefix %q", requestURI, wantPrefix)
	}

	query, err := url.ParseQuery(strings.SplitN(requestURI, "?", 2)[1])
	if err != nil {
		t.Fatalf("parse query: %v", err)
	}
	if query.Get("url") != delayTestURL || query.Get("timeout") != "5000" {
		t.Errorf("query = %v", query)
	}
}

func TestProbeDelayWithoutSecretSendsNoAuth(t *testing.T) {
	authCh := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCh <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"delay":7}`))
	}))
	t.Cleanup(server.Close)

	client := newCoreAPIClient(clashAPIConfig{
		ExternalController: strings.TrimPrefix(server.URL, "http://"),
	}, &logger{})

	delay, status, err := probeDelay(context.Background(), client, delayCandidate{Name: "node"})
	if err != nil || status != delaySuccess || delay != 7 {
		t.Fatalf("probeDelay = %d, %q, %v", delay, status, err)
	}
	if got := <-authCh; got != "" {
		t.Errorf("Authorization sent without a configured secret: %q", got)
	}
}

func TestDelayConcurrencyLimit(t *testing.T) {
	const nodeCount = 8
	members := make([]string, 0, nodeCount)
	proxies := map[string]any{}
	for i := 0; i < nodeCount; i++ {
		name := string(rune('A' + i))
		members = append(members, name)
		proxies[name] = map[string]any{"type": "Socks5"}
	}
	proxies["GLOBAL"] = map[string]any{"type": "Selector", "all": members}

	var active, maxActive int32
	client := newTestAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxies" {
			writeProxies(t, w, proxies)
			return
		}
		now := atomic.AddInt32(&active, 1)
		for {
			old := atomic.LoadInt32(&maxActive)
			if now <= old || atomic.CompareAndSwapInt32(&maxActive, old, now) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		atomic.AddInt32(&active, -1)
		_, _ = w.Write([]byte(`{"delay":5}`))
	})

	tester := newDelayTester(newDelayCache(), &logger{})
	tester.run(context.Background(), client)

	if maxActive > delayTestConcurrency {
		t.Errorf("max concurrent probes = %d, limit %d", maxActive, delayTestConcurrency)
	}
	if maxActive < 2 {
		t.Errorf("probes did not run concurrently (max = %d)", maxActive)
	}
}

func TestDelayTestSkippedWhenNotConfigured(t *testing.T) {
	client := newCoreAPIClient(clashAPIConfig{}, &logger{})
	tester := newDelayTester(newDelayCache(), &logger{})
	tester.run(context.Background(), client)
	if tester.start(client) {
		t.Fatal("start succeeded without a configured Clash API")
	}
}
