package main

import (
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
)

func (k coreKind) String() string {
	if k == coreMihomo {
		return "mihomo"
	}
	return "sing-box"
}

func parseCoreKind(value string) coreKind {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "mihomo":
		return coreMihomo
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
	addr := strings.TrimSpace(c.ExternalController)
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
// copy or the hosted yacd page, while mihomo passes controller details to the
// hosted page and requires a configured controller.
func (c clashAPIConfig) DashboardURL(kind coreKind) string {
	if kind == coreMihomo {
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

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}
