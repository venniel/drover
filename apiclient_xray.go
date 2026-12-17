package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

type xrayBalancerInfo struct {
	Override string
	Targets  []string
}

// xrayAPIClient talks to the running core through its own `xray api` command.
// Xray only exposes gRPC, and the bundled CLI already speaks it, so no gRPC
// dependency or generated protobuf code is needed in the tray process.
type xrayAPIClient struct {
	exePath string
	listen  string
	logger  *logger
}

func newXrayAPIClient(exePath, listen string, l *logger) *xrayAPIClient {
	return &xrayAPIClient{exePath: exePath, listen: strings.TrimSpace(listen), logger: l}
}

func (c *xrayAPIClient) isConfigured() bool {
	return c != nil && c.exePath != "" && (&xrayAPIConfig{Listen: c.listen}).IsConfigured()
}

func (c *xrayAPIClient) addr() string {
	return (&xrayAPIConfig{Listen: c.listen}).ConnectAddress()
}

func (c *xrayAPIClient) run(timeout time.Duration, args ...string) (string, error) {
	if !c.isConfigured() {
		return "", errors.New("Xray API is not configured.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, c.exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("xray %s timed out after %s.", args[0], timeout)
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return "", errors.New(detail)
		}
		return "", err
	}
	return stdout.String(), nil
}

func (c *xrayAPIClient) checkReady(timeout time.Duration) (string, bool) {
	if !c.isConfigured() {
		return "", false
	}

	c.log("API check...")
	if _, err := c.run(timeout, "api", "lso", "-json", "-s", c.addr()); err != nil {
		c.log("API check: failed. " + err.Error())
		return "", false
	}
	c.log("API check: successful.")

	version, err := c.version(timeout)
	if err != nil {
		c.log("Version query failed. " + err.Error())
		return "", true
	}
	return version, true
}

func (c *xrayAPIClient) version(timeout time.Duration) (string, error) {
	out, err := c.run(timeout, "version")
	if err != nil {
		return "", err
	}
	return parseXrayVersion(out), nil
}

func parseXrayVersion(out string) string {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "Xray") {
			return fields[1]
		}
	}
	return ""
}

func (c *xrayAPIClient) getBalancers(tags []string, timeout time.Duration) (map[string]xrayBalancerInfo, error) {
	if !c.isConfigured() {
		return nil, errors.New("Xray API is not configured.")
	}
	if len(tags) == 0 {
		return map[string]xrayBalancerInfo{}, nil
	}

	args := []string{"api", "bi", "-json", "-s", c.addr(), "--"}
	args = append(args, tags...)
	out, err := c.run(timeout, args...)
	if err != nil {
		return nil, err
	}
	return parseXrayBalancerInfos(out, tags)
}

func parseXrayBalancerInfos(out string, tags []string) (map[string]xrayBalancerInfo, error) {
	result := make(map[string]xrayBalancerInfo, len(tags))
	dec := json.NewDecoder(strings.NewReader(out))
	for _, tag := range tags {
		var payload struct {
			Balancer struct {
				Override *struct {
					Target string `json:"target"`
				} `json:"override"`
				PrincipleTarget *struct {
					Tag []string `json:"tag"`
				} `json:"principleTarget"`
			} `json:"balancer"`
		}
		if err := dec.Decode(&payload); err != nil {
			return nil, fmt.Errorf("invalid balancer response. %v", err)
		}

		info := xrayBalancerInfo{}
		if payload.Balancer.Override != nil {
			info.Override = payload.Balancer.Override.Target
		}
		if payload.Balancer.PrincipleTarget != nil {
			info.Targets = payload.Balancer.PrincipleTarget.Tag
		}
		result[tag] = info
	}
	return result, nil
}

// overrideBalancer forces a balancer to pick target, or clears the override
// when target is empty so the configured strategy selects again.
func (c *xrayAPIClient) overrideBalancer(balancerTag, target string, timeout time.Duration) error {
	if !c.isConfigured() {
		return errors.New("Xray API is not configured.")
	}
	if strings.TrimSpace(balancerTag) == "" {
		return errors.New("Balancer tag is empty.")
	}

	args := []string{"api", "bo", "-s", c.addr(), "-b", balancerTag}
	if target == "" {
		args = append(args, "-r")
	} else {
		args = append(args, "--", target)
	}
	_, err := c.run(timeout, args...)
	return err
}

func (c *xrayAPIClient) log(message string) {
	c.logger.log("API", message)
}
