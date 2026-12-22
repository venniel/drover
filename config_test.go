package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const sampleConfig = `{
  // mixed inbound used for the system proxy
  "inbounds": [
    {
      "type": "mixed",
      "tag": "mixed-in",
      "listen": "127.0.0.1",
      "listen_port": 1080,
    },
    {
      "type": "tun",
      "tag": "tun-in",
      "address": ["172.19.0.1/30"],
    },
  ],
  "outbounds": [
    {
      "type": "selector",
      "tag": "proxy-select",
      "outbounds": ["Proxy1", "Proxy2"],
      "default": "Proxy2",
    },
    {"type": "direct", "tag": "direct"},
  ],
  "experimental": {
    "clash_api": {
      "external_controller": "127.0.0.1:9090",
      "secret": "s3cret",
    }
  }
}`

func TestReadSingBoxConfig(t *testing.T) {
	cfg, err := readSingBoxConfig(sampleConfig)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}

	if cfg.ProxyHost != "127.0.0.1" || cfg.ProxyPort != 1080 {
		t.Errorf("mixed inbound = %q:%d", cfg.ProxyHost, cfg.ProxyPort)
	}
	if !cfg.HasTun {
		t.Error("tun inbound was not detected")
	}
	if len(cfg.Selectors) != 1 {
		t.Fatalf("selectors = %d, want 1", len(cfg.Selectors))
	}
	sel := cfg.Selectors[0]
	if sel.Name != "proxy-select" || len(sel.Outbounds) != 2 || sel.DefaultIndex != 1 || sel.DefaultName != "Proxy2" {
		t.Errorf("selector parsed incorrectly: %+v", sel)
	}
	if !cfg.ClashAPI.IsConfigured() || cfg.ClashAPI.ExternalController != "127.0.0.1:9090" || cfg.ClashAPI.Secret != "s3cret" {
		t.Errorf("clash api parsed incorrectly: %+v", cfg.ClashAPI)
	}
	if err := checkSingBoxConfig(cfg); err != nil {
		t.Errorf("checkSingBoxConfig: %v", err)
	}

	if !strings.Contains(cfg.ConfigWithTun, `"tun"`) {
		t.Error("ConfigWithTun should contain the tun inbound")
	}
	if strings.Contains(cfg.ConfigWithoutTun, `"tun"`) {
		t.Error("ConfigWithoutTun should not contain the tun inbound")
	}
	if !strings.Contains(cfg.ConfigWithoutTun, `"mixed"`) {
		t.Error("ConfigWithoutTun should keep other inbounds")
	}
	if strings.Contains(cfg.ConfigWithTun, "//") {
		t.Error("comments should be stripped from output JSON")
	}
	if cfg.Kind != coreSingBox {
		t.Errorf("Kind = %v, want sing-box", cfg.Kind)
	}
}

func TestReadSingBoxConfigCreatesClashAPI(t *testing.T) {
	jsonText := `{
	  "inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": 7890}],
	  "outbounds": [{"type": "selector", "tag": "sel", "outbounds": ["A", "B"]}]
	}`

	cfg, err := readSingBoxConfig(jsonText)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}
	if !cfg.ClashAPI.IsConfigured() {
		t.Error("clash_api should be created when selectors exist")
	}
	if cfg.ClashAPI.ExternalController != "127.0.0.1:9090" {
		t.Errorf("external controller = %q", cfg.ClashAPI.ExternalController)
	}
	if cfg.ClashAPI.Secret == "" {
		t.Error("generated secret should not be empty")
	}
	if !strings.Contains(cfg.ConfigWithTun, `"clash_api"`) {
		t.Error("generated clash_api should be written back to the config")
	}
	if cfg.Selectors[0].DefaultIndex != -1 {
		t.Errorf("DefaultIndex = %d, want -1 without a default", cfg.Selectors[0].DefaultIndex)
	}
}

func TestReadSingBoxConfigMixedOnly(t *testing.T) {
	cfg, err := readSingBoxConfig(`{
	  "inbounds": [{"type": "mixed", "tag": "mixed-in", "listen": "127.0.0.1", "listen_port": 2080}],
	  "outbounds": [{"type": "direct", "tag": "direct"}]
	}`)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}
	if cfg.ProxyHost != "127.0.0.1" || cfg.ProxyPort != 2080 || cfg.ProxyIsSocks {
		t.Errorf("proxy = %q:%d socks=%v, want 127.0.0.1:2080 socks=false",
			cfg.ProxyHost, cfg.ProxyPort, cfg.ProxyIsSocks)
	}
	if cfg.HasTun {
		t.Error("tun should not be detected")
	}
	if err := checkSingBoxConfig(cfg); err != nil {
		t.Errorf("checkSingBoxConfig: %v", err)
	}
	if cfg.ConfigWithTun != cfg.ConfigWithoutTun {
		t.Error("config without tun should be used as-is")
	}
	if !strings.Contains(cfg.ConfigWithTun, `"mixed-in"`) || !strings.Contains(cfg.ConfigWithTun, `"listen_port":2080`) {
		t.Errorf("serialized config lost the mixed inbound: %s", cfg.ConfigWithTun)
	}
}

func TestReadSingBoxConfigMixedListenHost(t *testing.T) {
	cases := []struct {
		inbound string
		host    string
		port    int
	}{
		{`{"type":"mixed","listen":"127.0.0.1","listen_port":2080}`, "127.0.0.1", 2080},
		{`{"type":"mixed","listen":"0.0.0.0","listen_port":2080}`, "127.0.0.1", 2080},
		{`{"type":"mixed","listen":"::","listen_port":2080}`, "127.0.0.1", 2080},
		{`{"type":"mixed","listen_port":2080}`, "127.0.0.1", 2080},
		{`{"type":"mixed","listen":"192.168.1.5","listen_port":2080}`, "192.168.1.5", 2080},
		{`{"type":"mixed","listen":"127.0.0.1","listen_port":0}`, "", 0},
		{`{"type":"mixed","listen":"127.0.0.1","listen_port":70000}`, "", 0},
	}
	for _, c := range cases {
		cfg, err := readSingBoxConfig(`{"inbounds":[` + c.inbound + `]}`)
		if err != nil {
			t.Fatalf("readSingBoxConfig(%s): %v", c.inbound, err)
		}
		if cfg.ProxyHost != c.host || cfg.ProxyPort != c.port {
			t.Errorf("inbound %s => %q:%d, want %q:%d",
				c.inbound, cfg.ProxyHost, cfg.ProxyPort, c.host, c.port)
		}
	}
}

func TestReadSingBoxConfigIgnoresUnusableAndNonMixedInbounds(t *testing.T) {
	cfg, err := readSingBoxConfig(`{
	  "inbounds": [
	    {"type": "mixed", "listen": "0.0.0.0", "listen_port": 70000},
	    {"type": "mixed", "listen": "127.0.0.1", "listen_port": 2080},
	    {"type": "mixed", "listen": "0.0.0.0", "listen_port": 0}
	  ]
	}`)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}
	if cfg.ProxyHost != "127.0.0.1" || cfg.ProxyPort != 2080 {
		t.Errorf("proxy = %q:%d, want 127.0.0.1:2080", cfg.ProxyHost, cfg.ProxyPort)
	}

	onlySocks, err := readSingBoxConfig(`{
	  "inbounds": [{"type": "socks", "tag": "socks-in", "listen": "127.0.0.1", "listen_port": 1080}]
	}`)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}
	if err := checkSingBoxConfig(onlySocks); err == nil {
		t.Error("expected an error when only a socks inbound exists")
	}
}

func TestReadSingBoxConfigErrors(t *testing.T) {
	if _, err := readSingBoxConfig("{broken"); err == nil {
		t.Error("expected an error for invalid JSON")
	}
	if _, err := readSingBoxConfig(`[1,2,3]`); err == nil {
		t.Error("expected an error for a non-object root")
	}

	cfg, err := readSingBoxConfig(`{"inbounds": [{"type": "tun"}]}`)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}
	if err := checkSingBoxConfig(cfg); err == nil {
		t.Error("expected an error when there is no mixed inbound")
	}
}

func TestReadSingBoxConfigCaseInsensitiveTypes(t *testing.T) {
	cfg, err := readSingBoxConfig(`{
	  "inbounds": [{"type": "MIXED", "listen": "0.0.0.0", "listen_port": 1081}, {"type": "Tun"}],
	  "outbounds": [{"type": "SELECTOR", "tag": "S", "outbounds": ["A"]}]
	}`)
	if err != nil {
		t.Fatalf("readSingBoxConfig: %v", err)
	}
	if cfg.ProxyPort != 1081 || !cfg.HasTun || len(cfg.Selectors) != 1 {
		t.Errorf("case-insensitive matching failed: %+v", cfg)
	}
}

func TestNormalizeJSON(t *testing.T) {
	input := `{
  // line comment
  "a": "http://example.com//x", /* block
  comment */
  "b": [1, 2,],
  "c": {"d": "quote\" inside",},
}`
	want := `{"a":"http://example.com//x","b":[1,2],"c":{"d":"quote\" inside"}}`
	if got := normalizeJSON(input); got != want {
		t.Errorf("normalizeJSON = %q, want %q", got, want)
	}
}

func TestNormalizeJSONEmptyContainers(t *testing.T) {
	input := "{\r\n\t\"a\": [ ],\r\n\t\"b\": { },\r\n}"
	want := `{"a":[],"b":{}}`
	if got := normalizeJSON(input); got != want {
		t.Errorf("normalizeJSON = %q, want %q", got, want)
	}
}

func TestClashAPIDashboardURLSingBox(t *testing.T) {
	online := "https://venniel.github.io/Yacd-meta"

	if got := (clashAPIConfig{}).DashboardURL(coreSingBox); got != online {
		t.Errorf("DashboardURL without external_ui = %q, want %q", got, online)
	}

	cfg := clashAPIConfig{ExternalController: "127.0.0.1:9090", ExternalUI: "ui"}
	if got, want := cfg.DashboardURL(coreSingBox), "http://127.0.0.1:9090/ui/"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg.ExternalController = "0.0.0.0:9090"
	if got, want := cfg.DashboardURL(coreSingBox), "http://127.0.0.1:9090/ui/"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg.ExternalController = "0.0.0.0"
	if got, want := cfg.DashboardURL(coreSingBox), "http://127.0.0.1/ui/"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalController: "127.0.0.1:9090", ExternalUI: "ui", Secret: "a b&c"}
	if got, want := cfg.DashboardURL(coreSingBox), "http://127.0.0.1:9090/ui/?secret=a+b%26c"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalController: "127.0.0.1:9090", ExternalUI: " https://example.com/ui/ "}
	if got, want := cfg.DashboardURL(coreSingBox), "https://example.com/ui/"; got != want {
		t.Errorf("DashboardURL with absolute external_ui = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalUI: "ui"}
	if got := cfg.DashboardURL(coreSingBox); got != online {
		t.Errorf("DashboardURL with external_ui but no controller = %q, want %q", got, online)
	}
}

// --- mihomo ---------------------------------------------------------------

const sampleYAML = `
mixed-port: 7890
bind-address: '*'
mode: rule
external-controller: '127.0.0.1:9090'
external-ui: ui
secret: s3cret
tun:
  enable: true
  stack: mixed
proxy-groups:
  - name: Proxy
    type: select
    proxies: [Proxy1, Proxy2]
  - name: Auto
    type: url-test
    proxies: [Proxy1]
proxies:
  - {name: Proxy1, type: trojan}
  - {name: Proxy2, type: trojan}
rules:
  - 'MATCH,Proxy'
`

func parseDocument(t *testing.T, text string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("generated YAML is invalid: %v", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		t.Fatal("generated YAML has no mapping root")
	}
	return doc.Content[0]
}

func tunEnabled(t *testing.T, text string) bool {
	t.Helper()
	root := parseDocument(t, text)
	tun := mappingChild(root, "tun")
	if tun == nil || tun.Kind != yaml.MappingNode {
		t.Fatal("rendered config has no tun mapping")
	}
	enable := mappingChild(tun, "enable")
	if enable == nil {
		t.Fatal("rendered config has no tun.enable")
	}
	return enable.Value == "true"
}

func TestReadConfigTextUTF16(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	text := "mixed-port: 7890\n"
	data := append([]byte{0xFF, 0xFE}, encodeUTF16LE(text)...)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := readConfigText(path)
	if err != nil {
		t.Fatalf("readConfigText: %v", err)
	}
	if got != text {
		t.Errorf("text = %q, want %q", got, text)
	}
}

func TestReadMihomoConfig(t *testing.T) {
	cfg, err := readMihomoConfig(sampleYAML)
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}

	if cfg.ProxyHost != "127.0.0.1" || cfg.ProxyPort != 7890 || cfg.ProxyIsSocks {
		t.Errorf("proxy = %q:%d socks=%v", cfg.ProxyHost, cfg.ProxyPort, cfg.ProxyIsSocks)
	}
	if !cfg.HasTun {
		t.Error("tun section was not detected")
	}
	if len(cfg.Selectors) != 1 {
		t.Fatalf("selectors = %d, want 1 (only select groups)", len(cfg.Selectors))
	}
	sel := cfg.Selectors[0]
	if sel.Name != "Proxy" || len(sel.Outbounds) != 2 || sel.DefaultIndex != -1 {
		t.Errorf("selector parsed incorrectly: %+v", sel)
	}
	if !cfg.ClashAPI.IsConfigured() || cfg.ClashAPI.ExternalController != "127.0.0.1:9090" ||
		cfg.ClashAPI.Secret != "s3cret" || cfg.ClashAPI.ExternalUI != "ui" {
		t.Errorf("clash api parsed incorrectly: %+v", cfg.ClashAPI)
	}
	if cfg.InjectAPI {
		t.Error("API should not be injected when external-controller is present")
	}
	if err := checkMihomoConfig(cfg); err != nil {
		t.Errorf("checkMihomoConfig: %v", err)
	}
	if strings.Join(cfg.FixedModes, ",") != "rule,global,direct" {
		t.Errorf("modes = %v", cfg.FixedModes)
	}
	if cfg.Kind != coreMihomo {
		t.Errorf("Kind = %v, want mihomo", cfg.Kind)
	}

	if !tunEnabled(t, cfg.ConfigWithTun) {
		t.Error("ConfigWithTun should enable tun")
	}
	if tunEnabled(t, cfg.ConfigWithoutTun) {
		t.Error("ConfigWithoutTun should disable tun")
	}
	if !strings.Contains(cfg.ConfigWithoutTun, "7890") || !strings.Contains(cfg.ConfigWithoutTun, "MATCH,Proxy") {
		t.Error("rendered config lost unrelated settings")
	}
}

func TestReadConcordConfig(t *testing.T) {
	cfg, err := readConcordConfig(sampleYAML)
	if err != nil {
		t.Fatalf("readConcordConfig: %v", err)
	}

	if cfg.Kind != coreConcord {
		t.Errorf("Kind = %v, want concord", cfg.Kind)
	}
	if cfg.ProxyHost != "127.0.0.1" || cfg.ProxyPort != 7890 || cfg.ProxyIsSocks {
		t.Errorf("proxy = %q:%d socks=%v", cfg.ProxyHost, cfg.ProxyPort, cfg.ProxyIsSocks)
	}
	if !cfg.HasTun {
		t.Error("tun section was not detected")
	}
	if len(cfg.Selectors) != 1 || cfg.Selectors[0].Name != "Proxy" {
		t.Fatalf("selectors parsed incorrectly: %+v", cfg.Selectors)
	}
	if !cfg.ClashAPI.IsConfigured() || cfg.ClashAPI.ExternalController != "127.0.0.1:9090" ||
		cfg.ClashAPI.Secret != "s3cret" || cfg.ClashAPI.ExternalUI != "ui" {
		t.Errorf("clash api parsed incorrectly: %+v", cfg.ClashAPI)
	}
	if cfg.InjectAPI {
		t.Error("concord never injects the controller through command-line flags")
	}
	if strings.Join(cfg.FixedModes, ",") != "rule,global,direct" {
		t.Errorf("modes = %v", cfg.FixedModes)
	}
	if !tunEnabled(t, cfg.ConfigWithTun) {
		t.Error("ConfigWithTun should enable tun")
	}
	if tunEnabled(t, cfg.ConfigWithoutTun) {
		t.Error("ConfigWithoutTun should disable tun")
	}
}

func TestReadConcordConfigInjectsAPI(t *testing.T) {
	text := "mixed-port: 7890\nport: 8080\n"
	cfg, err := readConcordConfig(text)
	if err != nil {
		t.Fatalf("readConcordConfig: %v", err)
	}
	if cfg.InjectAPI {
		t.Error("concord should write the controller into the profile, not use flags")
	}
	if cfg.ClashAPI.ExternalController != defaultExternalController || cfg.ClashAPI.Secret != defaultExternalSecret {
		t.Errorf("injected API = %+v", cfg.ClashAPI)
	}

	root := parseDocument(t, cfg.ConfigWithoutTun)
	if got := stringFromNode(mappingChild(root, "external-controller")); got != defaultExternalController {
		t.Errorf("external-controller = %q, want %q", got, defaultExternalController)
	}
	if got := stringFromNode(mappingChild(root, "secret")); got != defaultExternalSecret {
		t.Errorf("secret = %q, want %q", got, defaultExternalSecret)
	}
	if got := stringFromNode(mappingChild(root, "mixed-port")); got != "7890" {
		t.Errorf("mixed-port = %q, want 7890", got)
	}
}

func TestReadConcordConfigKeepsScriptOutOfModes(t *testing.T) {
	text := "mixed-port: 1080\nscript:\n  code: |\n    def main(ctx, md):\n      return md\n"
	cfg, err := readConcordConfig(text)
	if err != nil {
		t.Fatalf("readConcordConfig: %v", err)
	}
	if strings.Join(cfg.FixedModes, ",") != "rule,global,direct" {
		t.Errorf("modes with script = %v", cfg.FixedModes)
	}
}

func TestClashAPIDashboardURLConcord(t *testing.T) {
	online := onlineDashboardURL + "/"

	if got := (clashAPIConfig{}).DashboardURL(coreConcord); got != "" {
		t.Errorf("DashboardURL without controller = %q, want empty", got)
	}

	cfg := clashAPIConfig{ExternalController: "127.0.0.1:9090"}
	if got, want := cfg.DashboardURL(coreConcord), online+"?hostname=127.0.0.1&port=9090"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalController: "127.0.0.1:9090", ExternalUI: "ui", Secret: "s3cret"}
	if got, want := cfg.DashboardURL(coreConcord), "http://127.0.0.1:9090/ui/?secret=s3cret"; got != want {
		t.Errorf("DashboardURL with local external-ui = %q, want %q", got, want)
	}
}

func TestReadMihomoConfigProviderOnlyGroups(t *testing.T) {
	text := `
mixed-port: 7890
proxy-groups:
  - name: ProviderOnly
    type: select
    use: [nodes]
  - name: Mixed
    type: select
    proxies: [DIRECT]
    use: [nodes]
`
	cfg, err := readMihomoConfig(text)
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if len(cfg.Selectors) != 2 {
		t.Fatalf("selectors = %d, want 2", len(cfg.Selectors))
	}
	if cfg.Selectors[0].Name != "ProviderOnly" || len(cfg.Selectors[0].Outbounds) != 0 {
		t.Errorf("provider-only group parsed incorrectly: %+v", cfg.Selectors[0])
	}
	if cfg.Selectors[1].Name != "Mixed" || len(cfg.Selectors[1].Outbounds) != 1 {
		t.Errorf("mixed group parsed incorrectly: %+v", cfg.Selectors[1])
	}
}

func TestReadMihomoConfigInjectsAPI(t *testing.T) {
	text := `
mixed-port: 7890
proxy-groups:
  - name: Proxy
    type: select
    proxies: [A, B]
`
	cfg, err := readMihomoConfig(text)
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if !cfg.InjectAPI {
		t.Error("API should be injected when no controller is configured")
	}
	if cfg.ClashAPI.ExternalController != defaultExternalController || cfg.ClashAPI.Secret != defaultExternalSecret {
		t.Errorf("injected API = %+v", cfg.ClashAPI)
	}

	noGroups := "mixed-port: 7890\n"
	cfg, err = readMihomoConfig(noGroups)
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if !cfg.InjectAPI || !cfg.ClashAPI.IsConfigured() {
		t.Error("API should be injected even without select groups")
	}
	if cfg.ClashAPI.ExternalController != defaultExternalController || cfg.ClashAPI.Secret != defaultExternalSecret {
		t.Errorf("injected API = %+v", cfg.ClashAPI)
	}
}

func TestReadMihomoConfigModes(t *testing.T) {
	cfg, err := readMihomoConfig("mixed-port: 1080\nscript:\n  code: |\n    def main(ctx, md):\n      return md\n")
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if strings.Join(cfg.FixedModes, ",") != "rule,global,direct,script" {
		t.Errorf("modes with script = %v", cfg.FixedModes)
	}
}

func TestReadMihomoConfigPortPreference(t *testing.T) {
	cases := []struct {
		text  string
		port  int
		socks bool
	}{
		{"mixed-port: 7890\nport: 8080\nsocks-port: 1080\n", 7890, false},
		{"port: 8080\nsocks-port: 1080\n", 8080, false},
		{"socks-port: 1080\n", 1080, true},
		{"mixed-port: 70000\nport: 8080\n", 8080, false},
		{"socks-port: 70000\n", 0, false},
	}
	for _, c := range cases {
		cfg, err := readMihomoConfig(c.text)
		if err != nil {
			t.Fatalf("readMihomoConfig(%q): %v", c.text, err)
		}
		if cfg.ProxyPort != c.port || cfg.ProxyIsSocks != c.socks {
			t.Errorf("text %q => %d socks=%v, want %d socks=%v",
				c.text, cfg.ProxyPort, cfg.ProxyIsSocks, c.port, c.socks)
		}
	}
}

func TestProxyHostFromBindAddress(t *testing.T) {
	cases := map[string]string{
		"":            "127.0.0.1",
		"*":           "127.0.0.1",
		"0.0.0.0":     "127.0.0.1",
		"::":          "127.0.0.1",
		"[::]":        "127.0.0.1",
		"127.0.0.1":   "127.0.0.1",
		"192.168.1.5": "192.168.1.5",
		"1.2.3.4, ::": "1.2.3.4",
	}
	for value, want := range cases {
		if got := proxyHostFromBindAddress(value); got != want {
			t.Errorf("proxyHostFromBindAddress(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestReadMihomoConfigErrors(t *testing.T) {
	if _, err := readMihomoConfig("mixed-port: [unclosed"); err == nil {
		t.Error("expected an error for invalid YAML")
	}
	if _, err := readMihomoConfig("- a\n- b\n"); err == nil {
		t.Error("expected an error for a non-mapping root")
	}

	cfg, err := readMihomoConfig("mode: rule\n")
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if err := checkMihomoConfig(cfg); err == nil {
		t.Error("expected an error when there is no proxy port")
	}
}

func TestConfigWithoutTun(t *testing.T) {
	text := "mixed-port: 7890\n"
	cfg, err := readMihomoConfig(text)
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if cfg.HasTun {
		t.Error("tun should not be detected")
	}
	if cfg.ConfigWithTun != text || cfg.ConfigWithoutTun != text {
		t.Error("config without tun should be used as-is")
	}
}

func TestClashAPIDashboardURLMihomo(t *testing.T) {
	online := onlineDashboardURL + "/"

	if got := (clashAPIConfig{}).DashboardURL(coreMihomo); got != "" {
		t.Errorf("DashboardURL without controller = %q, want empty", got)
	}

	cfg := clashAPIConfig{ExternalController: "127.0.0.1:9090"}
	if got, want := cfg.DashboardURL(coreMihomo), online+"?hostname=127.0.0.1&port=9090"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg.ExternalController = "0.0.0.0:9090"
	if got, want := cfg.DashboardURL(coreMihomo), online+"?hostname=127.0.0.1&port=9090"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}
	if got, want := cfg.ConnectAddress(), "127.0.0.1:9090"; got != want {
		t.Errorf("ConnectAddress = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalController: "127.0.0.1:9090", Secret: "a b&c"}
	if got, want := cfg.DashboardURL(coreMihomo), online+"?hostname=127.0.0.1&port=9090&secret=a+b%26c"; got != want {
		t.Errorf("DashboardURL = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalController: "127.0.0.1:9090", ExternalUI: "ui", Secret: "s3cret"}
	if got, want := cfg.DashboardURL(coreMihomo), "http://127.0.0.1:9090/ui/?secret=s3cret"; got != want {
		t.Errorf("DashboardURL with local external-ui = %q, want %q", got, want)
	}

	cfg = clashAPIConfig{ExternalController: "127.0.0.1:9090", ExternalUI: " https://example.com/ui/ "}
	if got, want := cfg.DashboardURL(coreMihomo), "https://example.com/ui/"; got != want {
		t.Errorf("DashboardURL with URL external-ui = %q, want %q", got, want)
	}
}

func TestRenderKeepsCommentsAndFlowStyle(t *testing.T) {
	text := "# leading comment\nmixed-port: 7890\ntun:\n  enable: false\nproxies:\n  - {name: A, type: direct}\n"
	cfg, err := readMihomoConfig(text)
	if err != nil {
		t.Fatalf("readMihomoConfig: %v", err)
	}
	if !tunEnabled(t, cfg.ConfigWithTun) {
		t.Error("tun should be enabled in ConfigWithTun")
	}
	if !strings.Contains(cfg.ConfigWithTun, "leading comment") {
		t.Error("comments should survive rendering")
	}
	if !strings.Contains(cfg.ConfigWithTun, "{name: A, type: direct}") {
		t.Error("flow style should survive rendering")
	}
}

func TestResolveExternalUI(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("mixed-port: 7890\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	uiDir := filepath.Join(dir, "ui")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if got := resolveExternalUI(configPath, "ui"); got != uiDir {
		t.Errorf("resolveExternalUI(ui) = %q, want %q", got, uiDir)
	}
	if got := resolveExternalUI(configPath, "missing"); got != "" {
		t.Errorf("missing UI folder should not be overridden, got %q", got)
	}
	if got := resolveExternalUI(configPath, uiDir); got != "" {
		t.Errorf("absolute UI path needs no override, got %q", got)
	}
	if got := resolveExternalUI(configPath, "https://example.com/ui"); got != "" {
		t.Errorf("URL UI needs no override, got %q", got)
	}
	if got := resolveExternalUI(configPath, ""); got != "" {
		t.Errorf("empty UI should not be overridden, got %q", got)
	}
}
