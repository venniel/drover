package main

import (
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
)

var xraySpecialOutboundProtocols = map[string]bool{
	"freedom":   true,
	"blackhole": true,
	"dns":       true,
	"loopback":  true,
}

const (
	xrayAPIServiceHandler = "HandlerService"
	xrayAPIServiceRouting = "RoutingService"
)

type xrayOutboundEntry struct {
	Tag      string
	Protocol string
}

func readXrayConfig(text string) (parsedConfig, error) {
	cfg := parsedConfig{
		Kind:                  coreXray,
		XrayOutboundProtocols: map[string]string{},
	}

	normalized := normalizeJSON(text)
	dec := json.NewDecoder(strings.NewReader(normalized))
	dec.UseNumber()

	var rootValue any
	if err := dec.Decode(&rootValue); err != nil {
		return cfg, fmt.Errorf("Configuration file is corrupted or contains invalid JSON.")
	}
	root, ok := rootValue.(map[string]any)
	if !ok {
		return cfg, fmt.Errorf("Invalid JSON.")
	}

	parseXrayInbounds(root, &cfg)
	outbounds := parseXrayOutbounds(root, &cfg)
	apiListen, apiTag := prepareXrayAPI(root, outbounds)
	cfg.XrayAPI = xrayAPIConfig{Listen: apiListen}
	cfg.XrayAPITag = apiTag
	parseXrayBalancers(root, outbounds, apiTag, &cfg)

	withTun, err := marshalJSONCompact(root)
	if err != nil {
		return cfg, fmt.Errorf("Failed to serialize configuration.")
	}
	cfg.ConfigWithTun = withTun
	cfg.ConfigWithoutTun = withTun

	if cfg.HasTun {
		removeXrayTunInbounds(root)
		withoutTun, err := marshalJSONCompact(root)
		if err != nil {
			return cfg, fmt.Errorf("Failed to serialize configuration.")
		}
		cfg.ConfigWithoutTun = withoutTun
	}

	return cfg, nil
}

func checkXrayConfig(cfg parsedConfig) error {
	if cfg.ProxyHost == "" || cfg.ProxyPort < 1 {
		return fmt.Errorf("No suitable mixed, http, or socks inbound found for the system proxy.")
	}
	return nil
}

func parseXrayInbounds(root map[string]any, cfg *parsedConfig) {
	inbounds, ok := root["inbounds"].([]any)
	if !ok {
		return
	}

	bestPrio := 0
	for _, item := range inbounds {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		protocol := strings.ToLower(strings.TrimSpace(getString(obj, "protocol")))
		if protocol == "tun" {
			cfg.HasTun = true
			continue
		}

		prio := 0
		switch protocol {
		case "mixed":
			prio = 3
		case "http":
			prio = 2
		case "socks":
			// Xray's socks inbound dispatches by first byte and also serves
			// HTTP proxy requests (SOCKS4/4a/5 and HTTP on the same port).
			prio = 1
		default:
			continue
		}
		port := parseIntSafe(stringValue(obj["port"]))
		if port < 1 || prio <= bestPrio {
			continue
		}
		bestPrio = prio
		cfg.ProxyHost = xrayListenHost(getString(obj, "listen"))
		cfg.ProxyPort = port
		cfg.ProxyIsSocks = false
	}
}

func xrayListenHost(listen string) string {
	host := strings.TrimSpace(listen)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	switch strings.ToLower(host) {
	case "", "0.0.0.0", "::":
		return "127.0.0.1"
	}
	return host
}

func parseXrayOutbounds(root map[string]any, cfg *parsedConfig) []xrayOutboundEntry {
	var entries []xrayOutboundEntry
	outbounds, ok := root["outbounds"].([]any)
	if !ok {
		return entries
	}
	for _, item := range outbounds {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tag := strings.TrimSpace(getString(obj, "tag"))
		if tag == "" {
			continue
		}
		protocol := strings.ToLower(strings.TrimSpace(getString(obj, "protocol")))
		entries = append(entries, xrayOutboundEntry{Tag: tag, Protocol: protocol})
		if cfg.XrayOutboundProtocols != nil {
			cfg.XrayOutboundProtocols[tag] = protocol
		}
	}
	return entries
}

// prepareXrayAPI makes sure the temporary config exposes the gRPC services the
// tray needs. A missing api item gets a loopback listener on a fresh port so
// user configs stay untouched and no fixed port can conflict.
func prepareXrayAPI(root map[string]any, outbounds []xrayOutboundEntry) (listen, tag string) {
	apiVal, hasAPI := root["api"]
	apiObj, ok := apiVal.(map[string]any)
	if !hasAPI || !ok {
		tag = uniqueXrayAPITag(root, outbounds)
		listen, _ = freeLoopbackAddress()
		if listen == "" {
			return "", tag
		}
		root["api"] = map[string]any{
			"tag":      tag,
			"listen":   listen,
			"services": []any{xrayAPIServiceHandler, xrayAPIServiceRouting},
		}
		return listen, tag
	}

	tag = strings.TrimSpace(getString(apiObj, "tag"))
	listen = strings.TrimSpace(getString(apiObj, "listen"))
	if listen == "" && tag != "" {
		listen = xrayManualAPIListen(root, tag)
	}

	services := xrayStringList(apiObj["services"])
	changed := false
	for _, required := range []string{xrayAPIServiceHandler, xrayAPIServiceRouting} {
		found := false
		for _, service := range services {
			if strings.EqualFold(service, required) {
				found = true
				break
			}
		}
		if !found {
			services = append(services, required)
			changed = true
		}
	}
	if changed {
		values := make([]any, len(services))
		for i, service := range services {
			values[i] = service
		}
		apiObj["services"] = values
	}
	return listen, tag
}

func uniqueXrayAPITag(root map[string]any, outbounds []xrayOutboundEntry) string {
	used := make(map[string]bool, len(outbounds))
	for _, ob := range outbounds {
		used[ob.Tag] = true
	}
	if inbounds, ok := root["inbounds"].([]any); ok {
		for _, item := range inbounds {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if tag := strings.TrimSpace(getString(obj, "tag")); tag != "" {
				used[tag] = true
			}
		}
	}

	const base = "drover-api"
	if !used[base] {
		return base
	}
	for i := 1; ; i++ {
		candidate := base + "-" + strconv.Itoa(i)
		if !used[candidate] {
			return candidate
		}
	}
}

func freeLoopbackAddress() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr, nil
}

// xrayManualAPIListen resolves the address of the classic api inbound (tunnel
// protocol tagged like api.tag) for configs that do not use api.listen.
func xrayManualAPIListen(root map[string]any, apiTag string) string {
	inbounds, ok := root["inbounds"].([]any)
	if !ok {
		return ""
	}
	for _, item := range inbounds {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(getString(obj, "tag")) != apiTag {
			continue
		}
		port := parseIntSafe(stringValue(obj["port"]))
		if port < 1 {
			continue
		}
		return net.JoinHostPort(xrayListenHost(getString(obj, "listen")), strconv.Itoa(port))
	}
	return ""
}

func xrayStringList(v any) []string {
	switch list := v.(type) {
	case []any:
		result := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	case []string:
		return append([]string(nil), list...)
	default:
		return nil
	}
}

func parseXrayBalancers(root map[string]any, outbounds []xrayOutboundEntry, apiTag string, cfg *parsedConfig) {
	routing, ok := root["routing"].(map[string]any)
	if !ok {
		return
	}
	balancers, ok := routing["balancers"].([]any)
	if !ok {
		return
	}

	for _, item := range balancers {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tag := strings.TrimSpace(getString(obj, "tag"))
		if tag == "" {
			continue
		}
		prefixes := xrayStringList(obj["selector"])
		var members []string
		for _, ob := range outbounds {
			if ob.Tag == apiTag || xraySpecialOutboundProtocols[ob.Protocol] {
				continue
			}
			for _, prefix := range prefixes {
				if strings.HasPrefix(ob.Tag, prefix) {
					members = append(members, ob.Tag)
					break
				}
			}
		}
		if len(members) == 0 {
			continue
		}
		cfg.Selectors = append(cfg.Selectors, configSelector{
			Name:         tag,
			Outbounds:    append([]string{""}, members...),
			DefaultIndex: 0,
			Auto:         true,
		})
	}
}

func removeXrayTunInbounds(root map[string]any) {
	inbounds, ok := root["inbounds"].([]any)
	if !ok {
		return
	}
	kept := make([]any, 0, len(inbounds))
	for _, item := range inbounds {
		obj, ok := item.(map[string]any)
		if ok && strings.EqualFold(strings.TrimSpace(getString(obj, "protocol")), "tun") {
			continue
		}
		kept = append(kept, item)
	}
	root["inbounds"] = kept
}
