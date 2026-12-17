package main

import (
	"sync/atomic"
	"testing"
)

func TestTunActive(t *testing.T) {
	c := &controller{supervisor: &coreSupervisor{}}
	u := &mainUI{c: c}

	if u.tunActive() {
		t.Error("TUN should be inactive before it is selected")
	}

	u.isTunActive = true
	if u.tunActive() {
		t.Error("TUN should be inactive while the core is stopped")
	}

	atomic.StoreInt32(&c.supervisor.state, int32(csRunning))
	if !u.tunActive() {
		t.Error("TUN should be active with a running core")
	}

	u.c = nil
	if u.tunActive() {
		t.Error("TUN should be inactive without a controller")
	}
}

func TestTrayTip(t *testing.T) {
	c := &controller{supervisor: &coreSupervisor{}, configName: "test"}
	u := &mainUI{c: c}

	if got := u.trayTip(); got != appTitle {
		t.Errorf("idle tooltip = %q, want %q", got, appTitle)
	}

	u.isSystemProxyActive = true
	if got, want := u.trayTip(), "test·系统代理"; got != want {
		t.Errorf("system proxy tooltip = %q, want %q", got, want)
	}

	u.isTunActive = true
	if got, want := u.trayTip(), "test·系统代理"; got != want {
		t.Errorf("tun while stopped = %q, want %q", got, want)
	}

	atomic.StoreInt32(&c.supervisor.state, int32(csRunning))
	if got, want := u.trayTip(), "test·虚拟网卡和系统代理"; got != want {
		t.Errorf("tun and system proxy tooltip = %q, want %q", got, want)
	}

	u.isSystemProxyActive = false
	if got, want := u.trayTip(), "test·虚拟网卡"; got != want {
		t.Errorf("tun tooltip = %q, want %q", got, want)
	}
}

func TestCoreVersionLabel(t *testing.T) {
	sb := &controller{coreKind: coreSingBox, coreVersion: "v1.12.0"}
	if got := sb.menuVersionLabel(); got != "v1.12.0" {
		t.Errorf("sing-box label = %q, want v1.12.0", got)
	}

	mh := &controller{coreKind: coreMihomo, coreVersion: "v1.19.35"}
	if got := mh.menuVersionLabel(); got != "mihomo v1.19.35" {
		t.Errorf("mihomo label = %q, want mihomo v1.19.35", got)
	}

	xr := &controller{coreKind: coreXray, coreVersion: "26.11.9"}
	if got := xr.menuVersionLabel(); got != "xray 26.11.9" {
		t.Errorf("xray label = %q, want xray 26.11.9", got)
	}

	unknown := &controller{coreKind: coreMihomo}
	if got := unknown.menuVersionLabel(); got != "版本未知" {
		t.Errorf("unknown label = %q, want 版本未知", got)
	}
}
