package main

import (
	"encoding/json"
	"strings"
	"testing"
)

const sampleXrayConfig = `{
  // mixed inbound used for the system proxy
  "inbounds": [
    {"tag": "tun-in", "port": 0, "protocol": "tun", "settings": {"name": "utun10"}},
    {"tag": "socks-in", "listen": "127.0.0.1", "port": 1080, "protocol": "socks", "settings": {"auth": "noauth"}},
    {"tag": "http-in", "listen": "0.0.0.0", "port": 8080, "protocol": "http", "settings": {}},
    {"tag": "mixed-in", "listen": "127.0.0.1", "port": 1081, "protocol": "mixed", "settings": {}},
  ],
  "outbounds": [
    {"tag": "direct", "protocol": "freedom"},
    {"tag": "block", "protocol": "blackhole"},
    {"tag": "dns-out", "protocol": "dns"},
    {"tag": "proxy-us", "protocol": "hysteria"},
    {"tag": "proxy-jp", "protocol": "vless"},
    {"tag": "other", "protocol": "vless"},
  ],
  "routing": {
    "rules": [{"type": "field", "inboundTag": ["mixed-in"], "balancerTag": "proxy"}],
    "balancers": [
      {"tag": "proxy", "selector": ["proxy-"], "strategy": {"type": "roundRobin"}},
      {"tag": "everything", "selector": [""], "strategy": {"type": "random"}}
    ]
  }
}`

type xrayDecoded struct {
	API struct {
		Tag      string   `json:"tag"`
		Listen   string   `json:"listen"`
		Services []string `json:"services"`
	} `json:"api"`
	Inbounds []struct {
		Protocol string `json:"protocol"`
	} `json:"inbounds"`
}

func decodeXray(t *testing.T, text string) xrayDecoded {
	t.Helper()
	var decoded xrayDecoded
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("invalid xray config JSON: %v", err)
	}
	return decoded
}

func hasString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestReadXrayConfig(t *testing.T) {
	cfg, err := readXrayConfig(sampleXrayConfig)
	if err != nil {
		t.Fatalf("readXrayConfig: %v", err)
	}
	if cfg.Kind != coreXray {
		t.Errorf("Kind = %v, want xray", cfg.Kind)
	}
	if cfg.ProxyHost != "127.0.0.1" || cfg.ProxyPort != 1081 || cfg.ProxyIsSocks {
		t.Errorf("proxy = %q:%d socks=%v, want mixed 127.0.0.1:1081", cfg.ProxyHost, cfg.ProxyPort, cfg.ProxyIsSocks)
	}
	if !cfg.HasTun {
		t.Error("tun inbound was not detected")
	}
	if err := checkXrayConfig(cfg); err != nil {
		t.Errorf("checkXrayConfig: %v", err)
	}

	if len(cfg.Selectors) != 2 {
		t.Fatalf("selectors = %d, want 2", len(cfg.Selectors))
	}
	sel := cfg.Selectors[0]
	if sel.Name != "proxy" || !sel.Auto || sel.DefaultIndex != 0 || sel.DefaultName != "" {
		t.Errorf("selector metadata = %+v", sel)
	}
	if got := strings.Join(sel.Outbounds, ","); got != ",proxy-us,proxy-jp" {
		t.Errorf("proxy members = %q", got)
	}
	if got := strings.Join(cfg.Selectors[1].Outbounds, ","); got != ",proxy-us,proxy-jp,other" {
		t.Errorf("everything members = %q", got)
	}

	if !cfg.XrayAPI.IsConfigured() {
		t.Fatal("xray API should be injected when the config has none")
	}
	if cfg.XrayAPITag != "drover-api" {
		t.Errorf("XrayAPITag = %q, want drover-api", cfg.XrayAPITag)
	}
	if !strings.HasPrefix(cfg.XrayAPI.Listen, "127.0.0.1:") {
		t.Errorf("injected listen = %q, want loopback with port", cfg.XrayAPI.Listen)
	}
	if cfg.XrayOutboundProtocols["proxy-us"] != "hysteria" || cfg.XrayOutboundProtocols["direct"] != "freedom" {
		t.Errorf("outbound protocols = %v", cfg.XrayOutboundProtocols)
	}

	withTun := decodeXray(t, cfg.ConfigWithTun)
	if withTun.API.Tag != "drover-api" || withTun.API.Listen != cfg.XrayAPI.Listen {
		t.Errorf("injected api = %+v", withTun.API)
	}
	if !hasString(withTun.API.Services, "HandlerService") || !hasString(withTun.API.Services, "RoutingService") {
		t.Errorf("injected services = %v", withTun.API.Services)
	}
	if !hasProtocol(withTun, "tun") {
		t.Error("ConfigWithTun should contain the tun inbound")
	}

	withoutTun := decodeXray(t, cfg.ConfigWithoutTun)
	if hasProtocol(withoutTun, "tun") {
		t.Error("ConfigWithoutTun should not contain the tun inbound")
	}
	if !hasProtocol(withoutTun, "mixed") {
		t.Error("ConfigWithoutTun should keep other inbounds")
	}
	if !strings.Contains(cfg.ConfigWithTun, "proxy-us") || !strings.Contains(cfg.ConfigWithoutTun, "proxy-us") {
		t.Error("rendered configs should keep outbounds")
	}
	if strings.Contains(cfg.ConfigWithTun, "//") || strings.Contains(cfg.ConfigWithTun, "used for") {
		t.Error("comments should be stripped from rendered JSON")
	}
}

func hasProtocol(decoded xrayDecoded, protocol string) bool {
	for _, inbound := range decoded.Inbounds {
		if strings.EqualFold(inbound.Protocol, protocol) {
			return true
		}
	}
	return false
}

func TestReadXrayConfigProxyPriority(t *testing.T) {
	cases := []struct {
		name   string
		config string
		host   string
		port   int
		socks  bool
	}{
		{
			name:   "http beats earlier socks",
			config: `{"inbounds":[{"protocol":"socks","port":1080},{"protocol":"http","listen":"0.0.0.0","port":8080}],"outbounds":[]}`,
			host:   "127.0.0.1",
			port:   8080,
		},
		{
			// Xray's socks inbound also accepts HTTP proxy requests, so it
			// must not select the WinINet socks-only system proxy mode.
			name:   "socks fallback uses HTTP system proxy",
			config: `{"inbounds":[{"protocol":"socks","port":1080}],"outbounds":[]}`,
			host:   "127.0.0.1",
			port:   1080,
			socks:  false,
		},
		{
			name:   "default wildcard listen",
			config: `{"inbounds":[{"protocol":"tun","port":0}],"outbounds":[]}`,
			port:   0,
		},
		{
			name:   "out of range port ignored",
			config: `{"inbounds":[{"protocol":"mixed","listen":"127.0.0.1","port":70000}],"outbounds":[]}`,
			port:   0,
		},
		{
			name:   "invalid mixed port falls back to http",
			config: `{"inbounds":[{"protocol":"mixed","port":70000},{"protocol":"http","port":8080}],"outbounds":[]}`,
			host:   "127.0.0.1",
			port:   8080,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := readXrayConfig(tc.config)
			if err != nil {
				t.Fatalf("readXrayConfig: %v", err)
			}
			if cfg.ProxyHost != tc.host || cfg.ProxyPort != tc.port || cfg.ProxyIsSocks != tc.socks {
				t.Errorf("proxy = %q:%d socks=%v, want %q:%d socks=%v",
					cfg.ProxyHost, cfg.ProxyPort, cfg.ProxyIsSocks, tc.host, tc.port, tc.socks)
			}
		})
	}
}

func TestReadXrayConfigExistingAPI(t *testing.T) {
	text := `{
  "api": {"tag": "api", "listen": "0.0.0.0:10085", "services": ["StatsService", "routingservice"]},
  "inbounds": [{"listen": "127.0.0.1", "port": 1080, "protocol": "mixed"}],
  "outbounds": [{"tag": "proxy", "protocol": "vless"}]
}`
	cfg, err := readXrayConfig(text)
	if err != nil {
		t.Fatalf("readXrayConfig: %v", err)
	}
	if cfg.XrayAPI.Listen != "0.0.0.0:10085" || cfg.XrayAPI.ConnectAddress() != "127.0.0.1:10085" {
		t.Errorf("api = %+v, connect = %q", cfg.XrayAPI, cfg.XrayAPI.ConnectAddress())
	}
	if cfg.XrayAPITag != "api" {
		t.Errorf("XrayAPITag = %q, want api", cfg.XrayAPITag)
	}

	decoded := decodeXray(t, cfg.ConfigWithTun)
	want := []string{"StatsService", "routingservice", "HandlerService"}
	if strings.Join(decoded.API.Services, ",") != strings.Join(want, ",") {
		t.Errorf("services = %v, want %v", decoded.API.Services, want)
	}
	if cfg.HasTun || cfg.ConfigWithTun != cfg.ConfigWithoutTun {
		t.Error("config without tun should be reused as-is")
	}
}

func TestReadXrayConfigManualAPIInbound(t *testing.T) {
	text := `{
  "api": {"tag": "api", "services": []},
  "inbounds": [
    {"tag": "api", "listen": "127.0.0.1", "port": 10086, "protocol": "tunnel", "settings": {"rewriteAddress": "127.0.0.1"}},
    {"listen": "127.0.0.1", "port": 1080, "protocol": "mixed"}
  ],
  "outbounds": [{"tag": "proxy", "protocol": "vless"}]
}`
	cfg, err := readXrayConfig(text)
	if err != nil {
		t.Fatalf("readXrayConfig: %v", err)
	}
	if cfg.XrayAPI.ConnectAddress() != "127.0.0.1:10086" {
		t.Errorf("connect = %q, want 127.0.0.1:10086", cfg.XrayAPI.ConnectAddress())
	}
	decoded := decodeXray(t, cfg.ConfigWithTun)
	if !hasString(decoded.API.Services, "HandlerService") || !hasString(decoded.API.Services, "RoutingService") {
		t.Errorf("services = %v", decoded.API.Services)
	}
}

func TestReadXrayConfigAPITagCollision(t *testing.T) {
	text := `{
  "inbounds": [{"listen": "127.0.0.1", "port": 1080, "protocol": "mixed"}],
  "outbounds": [{"tag": "drover-api", "protocol": "vless"}],
  "routing": {"balancers": [{"tag": "all", "selector": [""]}]}
}`
	cfg, err := readXrayConfig(text)
	if err != nil {
		t.Fatalf("readXrayConfig: %v", err)
	}
	if cfg.XrayAPITag != "drover-api-1" {
		t.Errorf("XrayAPITag = %q, want drover-api-1", cfg.XrayAPITag)
	}
	if len(cfg.Selectors) != 1 || strings.Join(cfg.Selectors[0].Outbounds, ",") != ",drover-api" {
		t.Errorf("selectors = %+v", cfg.Selectors)
	}
}

func TestReadXrayConfigErrors(t *testing.T) {
	if _, err := readXrayConfig("{\"inbounds\": ["); err == nil {
		t.Error("expected an error for invalid JSON")
	}
	if _, err := readXrayConfig("[1, 2]"); err == nil {
		t.Error("expected an error for a non-object root")
	}

	cfg, err := readXrayConfig(`{"inbounds":[{"protocol":"tun","port":0}],"outbounds":[]}`)
	if err != nil {
		t.Fatalf("readXrayConfig: %v", err)
	}
	if err := checkXrayConfig(cfg); err == nil {
		t.Error("expected an error when there is no proxy inbound")
	}
}

func TestMergeSelectorMembers(t *testing.T) {
	sel := configSelector{Name: "proxy", Outbounds: []string{"", "a", "b"}, Auto: true}
	merged := mergeSelectorMembers(sel, []string{"c", "b", "a"})
	if got := strings.Join(merged, ","); got != ",a,b,c" {
		t.Errorf("merged = %q, want ,a,b,c", got)
	}
	if merged[0] != "" {
		t.Errorf("auto entry should stay first, got %q", merged[0])
	}

	plain := configSelector{Name: "sel", Outbounds: []string{"x"}}
	if got := strings.Join(mergeSelectorMembers(plain, []string{"y", "z"}), ","); got != "y,z" {
		t.Errorf("plain merged = %q, want y,z", got)
	}
}
