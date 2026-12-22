package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	defaultExternalController = "127.0.0.1:9090"
	defaultExternalSecret     = "1234"
)

func readMihomoConfig(text string) (parsedConfig, error) {
	return readClashConfig(text, coreMihomo)
}

func readConcordConfig(text string) (parsedConfig, error) {
	return readClashConfig(text, coreConcord)
}

// readClashConfig parses the Clash profile shared by mihomo and concord. The
// two cores accept the same YAML, but inject a missing controller differently:
// mihomo gets command-line flags, while concord needs the keys written into the
// profile it is started with.
func readClashConfig(text string, kind coreKind) (parsedConfig, error) {
	cfg := parsedConfig{Kind: kind}

	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return cfg, fmt.Errorf("Configuration file is corrupted or contains invalid YAML.")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return cfg, fmt.Errorf("Invalid configuration: expected a YAML mapping at the top level.")
	}
	root := doc.Content[0]

	mixedPort := intFromNode(mappingChild(root, "mixed-port"))
	httpPort := intFromNode(mappingChild(root, "port"))
	socksPort := intFromNode(mappingChild(root, "socks-port"))
	switch {
	case validProxyPort(mixedPort):
		cfg.ProxyPort = mixedPort
	case validProxyPort(httpPort):
		cfg.ProxyPort = httpPort
	case validProxyPort(socksPort):
		cfg.ProxyPort = socksPort
		cfg.ProxyIsSocks = true
	}

	cfg.ProxyHost = proxyHostFromBindAddress(stringFromNode(mappingChild(root, "bind-address")))

	if groups := mappingChild(root, "proxy-groups"); groups != nil && groups.Kind == yaml.SequenceNode {
		for _, group := range groups.Content {
			if group.Kind != yaml.MappingNode {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(stringFromNode(mappingChild(group, "type"))), "select") {
				continue
			}
			name := strings.TrimSpace(stringFromNode(mappingChild(group, "name")))
			if name == "" {
				continue
			}
			var outbounds []string
			if list := mappingChild(group, "proxies"); list != nil && list.Kind == yaml.SequenceNode {
				for _, item := range list.Content {
					if value := strings.TrimSpace(stringFromNode(item)); value != "" {
						outbounds = append(outbounds, value)
					}
				}
			}
			cfg.Selectors = append(cfg.Selectors, configSelector{
				Name:         name,
				Outbounds:    outbounds,
				DefaultIndex: -1,
			})
		}
	}

	tun := mappingChild(root, "tun")
	cfg.HasTun = tun != nil && tun.Kind == yaml.MappingNode

	cfg.ClashAPI = clashAPIConfig{
		ExternalController: strings.TrimSpace(stringFromNode(mappingChild(root, "external-controller"))),
		ExternalUI:         strings.TrimSpace(stringFromNode(mappingChild(root, "external-ui"))),
		Secret:             stringFromNode(mappingChild(root, "secret")),
	}
	baseText := text
	if !cfg.ClashAPI.IsConfigured() {
		cfg.ClashAPI.ExternalController = defaultExternalController
		cfg.ClashAPI.Secret = defaultExternalSecret
		if kind == coreConcord {
			// Concord has no -ext-ctl/-secret switches, so the profile itself
			// has to carry the controller it should serve.
			setMappingString(root, "external-controller", cfg.ClashAPI.ExternalController)
			setMappingString(root, "secret", cfg.ClashAPI.Secret)
			rendered, err := encodeYAML(&doc)
			if err != nil {
				return cfg, fmt.Errorf("Failed to serialize configuration.")
			}
			baseText = rendered
		} else {
			cfg.InjectAPI = true
		}
	}

	cfg.FixedModes = []string{"rule", "global", "direct"}
	// Script mode is a mihomo feature; concord rejects profiles that ask for it.
	if kind == coreMihomo && mappingChild(root, "script") != nil {
		cfg.FixedModes = append(cfg.FixedModes, "script")
	}

	cfg.ConfigWithTun = baseText
	cfg.ConfigWithoutTun = baseText
	if cfg.HasTun {
		withTun, err := renderConfigWithTun(baseText, true)
		if err != nil {
			return cfg, fmt.Errorf("Failed to serialize configuration.")
		}
		withoutTun, err := renderConfigWithTun(baseText, false)
		if err != nil {
			return cfg, fmt.Errorf("Failed to serialize configuration.")
		}
		cfg.ConfigWithTun = withTun
		cfg.ConfigWithoutTun = withoutTun
	}

	return cfg, nil
}

func checkMihomoConfig(cfg parsedConfig) error {
	if !validProxyPort(cfg.ProxyPort) {
		return fmt.Errorf("No suitable mixed-port or port found for the system proxy.")
	}
	return nil
}

func proxyHostFromBindAddress(value string) string {
	host := strings.TrimSpace(value)
	if index := strings.IndexByte(host, ','); index >= 0 {
		host = strings.TrimSpace(host[:index])
	}
	switch strings.ToLower(host) {
	case "", "*", "0.0.0.0", "::", "[::]":
		return "127.0.0.1"
	}
	return host
}

func renderConfigWithTun(text string, enable bool) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return "", err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("invalid root")
	}
	root := doc.Content[0]

	tun := mappingChild(root, "tun")
	if tun == nil || tun.Kind != yaml.MappingNode {
		tun = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMappingNode(root, "tun", tun)
	}
	setMappingBool(tun, "enable", enable)

	return encodeYAML(&doc)
}

func encodeYAML(doc *yaml.Node) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		enc.Close()
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func mappingChild(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			return m.Content[i+1]
		}
	}
	return nil
}

func setMappingNode(m *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			m.Content[i+1] = value
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		value)
}

func setMappingBool(m *yaml.Node, key string, value bool) {
	scalar := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(value)}
	setMappingNode(m, key, scalar)
}

func setMappingString(m *yaml.Node, key, value string) {
	scalar := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	setMappingNode(m, key, scalar)
}

func stringFromNode(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func intFromNode(n *yaml.Node) int {
	if n == nil || n.Kind != yaml.ScalarNode {
		return 0
	}
	value, err := strconv.Atoi(strings.TrimSpace(n.Value))
	if err != nil {
		return 0
	}
	return value
}

// resolveExternalUI returns the local dashboard directory to pass to mihomo
// when the config names a relative external-ui folder that exists next to the
// config file.
func resolveExternalUI(configPath, ui string) string {
	ui = strings.TrimSpace(ui)
	if ui == "" || filepath.IsAbs(ui) {
		return ""
	}
	if hasPrefixFold(ui, "http://") || hasPrefixFold(ui, "https://") {
		return ""
	}
	candidate := filepath.Join(filepath.Dir(configPath), ui)
	if dirExists(candidate) {
		return candidate
	}
	return ""
}
