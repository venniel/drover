package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

type coreKind int

const (
	coreSingBox coreKind = iota
	coreMihomo
	coreXray
	coreConcord

	coreKindCount = int(coreConcord) + 1
)

func (k coreKind) String() string {
	switch k {
	case coreMihomo:
		return "mihomo"
	case coreXray:
		return "xray"
	case coreConcord:
		return "concord"
	}
	return "sing-box"
}

func parseCoreKind(value string) coreKind {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "mihomo":
		return coreMihomo
	case "xray":
		return coreXray
	case "concord":
		return coreConcord
	default:
		return coreSingBox
	}
}

func coreKindToValue(kind coreKind) string {
	return kind.String()
}

type configSelector struct {
	Name         string
	Outbounds    []string
	DefaultIndex int
	DefaultName  string
	// Auto marks an Xray balancer group whose first entry is an empty tag that
	// clears the balancer override and returns to the strategy's own selection.
	Auto bool
}

type clashAPIConfig struct {
	ExternalController string
	ExternalUI         string
	Secret             string
}

func (c clashAPIConfig) IsConfigured() bool {
	return strings.TrimSpace(c.ExternalController) != ""
}

// ConnectAddress returns the address the HTTP client should dial. A controller
// bound to a wildcard address is reached through loopback instead.
func (c clashAPIConfig) ConnectAddress() string {
	return loopbackConnectAddress(c.ExternalController)
}

// xrayAPIConfig is the gRPC endpoint exposed by Xray's api config item. Xray
// has no HTTP controller and no secret, so only the listen address is needed.
type xrayAPIConfig struct {
	Listen string
}

func (c xrayAPIConfig) IsConfigured() bool {
	return strings.TrimSpace(c.Listen) != ""
}

func (c xrayAPIConfig) ConnectAddress() string {
	return loopbackConnectAddress(c.Listen)
}

func loopbackConnectAddress(raw string) string {
	addr := strings.TrimSpace(raw)
	addr = strings.TrimPrefix(addr, "http://")
	addr = strings.TrimPrefix(addr, "https://")
	addr = strings.TrimSuffix(addr, "/")

	switch {
	case strings.HasPrefix(addr, "0.0.0.0:"):
		addr = "127.0.0.1:" + addr[len("0.0.0.0:"):]
	case strings.HasPrefix(addr, "[::]:"):
		addr = "127.0.0.1:" + addr[len("[::]:"):]
	case strings.HasPrefix(addr, ":"):
		addr = "127.0.0.1" + addr
	case addr == "0.0.0.0", addr == "::", addr == "[::]":
		addr = "127.0.0.1"
	}
	return addr
}

// onlineDashboardURL is opened when the config does not serve a dashboard
// of its own.
const onlineDashboardURL = "https://venniel.github.io/Yacd-meta"

// DashboardURL returns the address opened by the tray menu's dashboard item.
// Each core keeps its original behavior: sing-box points at the core-served
// copy or the hosted yacd page, while mihomo and concord pass controller
// details to the served UI or the hosted page and require a configured
// controller.
func (c clashAPIConfig) DashboardURL(kind coreKind) string {
	if kind == coreXray {
		return ""
	}
	if kind == coreMihomo || kind == coreConcord {
		if !c.IsConfigured() {
			return ""
		}
		ui := strings.TrimSpace(c.ExternalUI)
		if hasPrefixFold(ui, "http://") || hasPrefixFold(ui, "https://") {
			return ui
		}
		if ui != "" {
			base := "http://" + c.ConnectAddress() + "/ui/"
			if c.Secret != "" {
				base += "?secret=" + url.QueryEscape(c.Secret)
			}
			return base
		}

		values := url.Values{}
		host, port := splitHostPort(c.ConnectAddress())
		if host != "" {
			values.Set("hostname", host)
		}
		if port != "" {
			values.Set("port", port)
		}
		if c.Secret != "" {
			values.Set("secret", c.Secret)
		}
		return onlineDashboardURL + "/?" + values.Encode()
	}

	ui := strings.TrimSpace(c.ExternalUI)
	if ui == "" {
		return onlineDashboardURL
	}
	if hasPrefixFold(ui, "http://") || hasPrefixFold(ui, "https://") {
		return ui
	}
	if c.ExternalController == "" {
		return onlineDashboardURL
	}

	host := c.ExternalController
	if strings.HasPrefix(host, "0.0.0.0:") {
		host = "127.0.0.1" + host[len("0.0.0.0"):]
	} else if host == "0.0.0.0" {
		host = "127.0.0.1"
	}

	base := "http://" + host + "/ui/"
	if c.Secret != "" {
		base += "?secret=" + url.QueryEscape(c.Secret)
	}
	return base
}

func splitHostPort(address string) (string, string) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return address, ""
	}
	return host, port
}

type parsedConfig struct {
	Kind             coreKind
	ClashAPI         clashAPIConfig
	Selectors        []configSelector
	ProxyHost        string
	ProxyPort        int
	ProxyIsSocks     bool
	HasTun           bool
	ConfigWithTun    string
	ConfigWithoutTun string

	// mihomo passes a temporary config file and injects the controller
	// through command-line flags when the config has none.
	InjectAPI  bool
	FixedModes []string
	ExternalUI string

	// Xray API endpoint and outbound metadata used to filter balancer members.
	XrayAPI               xrayAPIConfig
	XrayOutboundProtocols map[string]string
	XrayAPITag            string
}

func readConfigText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("Configuration file not found.")
		}
		return "", fmt.Errorf("Failed to read configuration file.")
	}
	text, _ := decodeTextBytes(data)
	return text, nil
}

func decodeJSONObject(text string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(normalizeJSON(text)))
	dec.UseNumber()

	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("Configuration file is corrupted or contains invalid JSON.")
	}
	root, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Invalid JSON.")
	}
	return root, nil
}

func validProxyPort(port int) bool {
	return port >= 1 && port <= 65535
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}
