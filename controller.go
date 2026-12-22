package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
)

type controllerEventKind int

const (
	cevError controllerEventKind = iota
	cevRunning
	cevCoreEvent
	cevClashModes
)

type controllerEvent struct {
	Kind      controllerEventKind
	Msg       string
	CoreEvent coreEvent
}

type controller struct {
	supervisor  *coreSupervisor
	logger      *logger
	optionsFile string
	options     appOptions
	cfg         parsedConfig
	selectors   []configSelector
	configName  string
	coreKind    coreKind

	currentProcessDir string
	isElevated        bool
	isTunActive       bool
	wantsTun          bool
	clashMode         string
	clashModes        []string
	coreVersion       string

	selectorStates       map[string]string
	selectorQueryPending bool
	selectorSerial       int

	delayCache *delayCache
	speedTest  *delayTester

	mu                sync.Mutex
	dispatch          func(func())
	pendingOps        []func()
	onEvent           func(controllerEvent)
	pendingEvents     []controllerEvent
	notifyHwnd        uintptr
	shutdownRequested bool
	shutdownCompleted bool
	destroying        bool
}

func configFileStem(path string) string {
	name := filepath.Base(path)
	return strings.TrimSuffix(name, filepath.Ext(name))
}

func readCoreConfig(kind coreKind, text string) (parsedConfig, error) {
	switch kind {
	case coreMihomo:
		cfg, err := readMihomoConfig(text)
		if err != nil {
			return cfg, err
		}
		return cfg, checkMihomoConfig(cfg)
	case coreConcord:
		cfg, err := readConcordConfig(text)
		if err != nil {
			return cfg, err
		}
		return cfg, checkMihomoConfig(cfg)
	case coreXray:
		cfg, err := readXrayConfig(text)
		if err != nil {
			return cfg, err
		}
		return cfg, checkXrayConfig(cfg)
	default:
		cfg, err := readSingBoxConfig(text)
		if err != nil {
			return cfg, err
		}
		return cfg, checkSingBoxConfig(cfg)
	}
}

func newController(flags appFlags) (*controller, error) {
	c := &controller{}
	c.currentProcessDir = includeTrailingPathDelimiter(filepath.Dir(currentExecutablePath()))
	c.optionsFile = c.currentProcessDir + optionsFilename
	c.options = loadOptions(c.optionsFile)
	c.coreKind = c.options.Core
	configPath := c.options.coreConfigFile(c.coreKind)
	c.configName = configFileStem(configPath)
	c.logger = newLogger(c.options.LogFile)
	c.delayCache = newDelayCache()
	c.speedTest = newDelayTester(c.delayCache, c.logger)

	fail := func(err error) (*controller, error) {
		c.logger.close()
		return nil, err
	}

	text, err := readConfigText(configPath)
	if err != nil {
		return fail(err)
	}
	cfg, err := readCoreConfig(c.coreKind, text)
	if err != nil {
		return fail(err)
	}
	c.cfg = cfg
	c.selectors = slices.Clone(cfg.Selectors)
	c.clashModes = slices.Clone(cfg.FixedModes)

	c.wantsTun = cfg.HasTun && c.options.TunStartMode == tsmOn
	if flags.has(afTun) {
		c.wantsTun = true
		if cfg.HasTun {
			c.storeTun(true)
		}
	}

	c.isElevated = isProcessElevated()

	corePath := c.options.coreExe(c.coreKind)
	if !fileExists(corePath) {
		return fail(fmt.Errorf("%s executable not found.", c.coreKind.String()))
	}

	if c.coreKind == coreMihomo || c.coreKind == coreConcord {
		homeDir := filepath.Join(filepath.Dir(corePath), coreWorkDirName)
		if err := os.MkdirAll(homeDir, 0o755); err != nil {
			return fail(fmt.Errorf("Failed to create the core data directory %s: %v", homeDir, err))
		}
	}

	externalUI := ""
	if c.coreKind == coreMihomo {
		externalUI = resolveExternalUI(configPath, cfg.ClashAPI.ExternalUI)
	}
	c.supervisor = newCoreSupervisor(c.coreKind, corePath, externalUI, cfg, c.logger, c.dispatchCoreEvent)

	return c, nil
}

func (c *controller) setDispatch(dispatch func(func())) {
	c.mu.Lock()
	c.dispatch = dispatch
	ops := c.pendingOps
	c.pendingOps = nil
	c.mu.Unlock()

	for _, op := range ops {
		dispatch(op)
	}
}

func (c *controller) setOnEvent(handler func(controllerEvent)) {
	c.mu.Lock()
	c.onEvent = handler
	events := c.pendingEvents
	c.pendingEvents = nil
	c.mu.Unlock()

	for _, ev := range events {
		handler(ev)
	}
}

func (c *controller) postToUI(fn func()) {
	c.mu.Lock()
	if c.dispatch != nil {
		dispatch := c.dispatch
		c.mu.Unlock()
		dispatch(fn)
		return
	}
	c.pendingOps = append(c.pendingOps, fn)
	c.mu.Unlock()
}

func (c *controller) dispatchCoreEvent(ev coreEvent) {
	c.postToUI(func() { c.handleCoreEvent(ev) })
}

func (c *controller) handleCoreEvent(ev coreEvent) {
	c.mu.Lock()
	stopping := c.destroying || c.shutdownRequested
	c.mu.Unlock()
	if stopping {
		return
	}

	switch ev.Kind {
	case cekState:
		switch ev.State {
		case csRunning:
			c.notifyEvent(controllerEvent{Kind: cevRunning})
		case csFailed:
			// The core instance is gone, so its delay results are stale.
			c.speedTest.cancelRound()
			c.delayCache.reset()
			c.notifyEvent(controllerEvent{Kind: cevError, Msg: ev.Msg})
		}

	case cekError:
		c.notifyEvent(controllerEvent{Kind: cevError, Msg: ev.Msg})

	case cekAPIReady:
		c.coreVersion = ev.Version
		c.refreshSelectorStates()

	case cekConfigModes, cekModeDone:
		c.clashMode = ev.Mode
		if len(ev.Modes) > 0 {
			c.clashModes = ev.Modes
		}
		c.notifyEvent(controllerEvent{Kind: cevClashModes})

	case cekSelectorStates:
		c.selectorQueryPending = false
		if ev.SelectorSerial != c.selectorSerial {
			return
		}
		if c.selectorStates == nil {
			c.selectorStates = map[string]string{}
		}
		for name, now := range ev.SelectorNow {
			c.selectorStates[name] = now
		}

	case cekSelectorDone:
		c.notifyEvent(controllerEvent{Kind: cevCoreEvent, CoreEvent: ev})
	}
}

func (c *controller) notifyEvent(ev controllerEvent) {
	c.mu.Lock()
	if c.onEvent == nil {
		c.pendingEvents = append(c.pendingEvents, ev)
		c.mu.Unlock()
		return
	}
	handler := c.onEvent
	c.mu.Unlock()
	handler(ev)
}

func (c *controller) setNotifyHandle(hwnd uintptr) {
	c.mu.Lock()
	c.notifyHwnd = hwnd
	c.mu.Unlock()
}

func (c *controller) setSelectorMenuLayout(layout selectorMenuLayout) {
	c.options.SelectorMenuLayout = layout
}

func (c *controller) needsElevation() bool {
	return c.wantsTun && c.cfg.HasTun && !c.isElevated
}

func (c *controller) systemProxyEnabled() bool {
	return c.options.SystemProxyAuto
}

func (c *controller) storeSystemProxy(value bool) {
	c.options.SystemProxyAuto = value
	if err := saveSystemProxyState(c.optionsFile, value); err != nil {
		c.log("Failed to persist system proxy state. " + err.Error())
	}
}

func (c *controller) storeTun(value bool) {
	c.wantsTun = value
	c.options.TunStartMode = tsmOff
	if value {
		c.options.TunStartMode = tsmOn
	}
	if err := saveTunState(c.optionsFile, value); err != nil {
		c.log("Failed to persist TUN state. " + err.Error())
	}
}

func (c *controller) editSelector(selectorIdx, outboundIdx, requestID int) bool {
	if selectorIdx < 0 || selectorIdx >= len(c.selectors) {
		return false
	}
	selector := c.selectors[selectorIdx]
	if outboundIdx < 0 || outboundIdx >= len(selector.Outbounds) {
		return false
	}

	c.selectorSerial++
	c.selectors[selectorIdx].DefaultIndex = outboundIdx
	if c.selectorStates == nil {
		c.selectorStates = map[string]string{}
	}
	c.selectorStates[selector.Name] = selector.Outbounds[outboundIdx]

	task := selectorTask{Name: selector.Name, Value: selector.Outbounds[outboundIdx]}
	return c.supervisor.requestSetSelectors([]selectorTask{task}, requestID)
}

// refreshSelectorStates asks the core for the active outbound of every selector.
// The request runs in the background so opening the menu is never blocked.
func (c *controller) refreshSelectorStates() {
	if len(c.selectors) == 0 || c.selectorQueryPending {
		return
	}
	names := make([]string, 0, len(c.selectors))
	for _, selector := range c.selectors {
		names = append(names, selector.Name)
	}
	c.selectorQueryPending = c.supervisor.requestQuerySelectorStates(names, c.selectorSerial)
}

// refreshSelectorSnapshot loads the complete member lists (including nodes from
// proxy providers) and the current selections before the tray menu is built.
func (c *controller) refreshSelectorSnapshot() {
	if len(c.selectors) == 0 {
		return
	}

	names := make([]string, 0, len(c.selectors))
	for _, selector := range c.selectors {
		names = append(names, selector.Name)
	}

	snapshot := c.supervisor.querySelectorSnapshot(names)
	if c.selectorStates == nil {
		c.selectorStates = map[string]string{}
	}
	for i := range c.selectors {
		name := c.selectors[i].Name
		if members, ok := snapshot.Members[name]; ok {
			c.selectors[i].Outbounds = mergeSelectorMembers(c.selectors[i], members)
			if c.selectors[i].Auto {
				c.selectors[i].DefaultIndex = 0
			} else {
				c.selectors[i].DefaultIndex = -1
			}
		}
		if now, ok := snapshot.States[name]; ok {
			c.selectorStates[name] = now
		}
	}
}

// mergeSelectorMembers keeps the Xray balancer's synthetic auto entry and
// preserves the existing member order for members the core still reports.
func mergeSelectorMembers(sel configSelector, live []string) []string {
	if !sel.Auto {
		return slices.Clone(live)
	}

	inLive := make(map[string]bool, len(live))
	for _, member := range live {
		inLive[member] = true
	}

	merged := make([]string, 1, len(live)+1)
	seen := make(map[string]bool, len(live))
	for _, member := range sel.Outbounds[1:] {
		if inLive[member] && !seen[member] {
			merged = append(merged, member)
			seen[member] = true
		}
	}
	var extras []string
	for _, member := range live {
		if member != "" && !seen[member] {
			extras = append(extras, member)
			seen[member] = true
		}
	}
	sort.Strings(extras)
	return append(merged, extras...)
}

func (c *controller) selectorNow(name string) (string, bool) {
	value, ok := c.selectorStates[name]
	return value, ok
}

func (c *controller) supportsSpeedTest() bool {
	return c.coreKind != coreXray
}

// startSpeedTest launches a background delay test round. It never blocks the
// menu command handler and is a no-op while a round is already running.
func (c *controller) startSpeedTest() bool {
	if !c.supportsSpeedTest() {
		c.log("Delay test skipped: not supported by this core.")
		return false
	}
	if c.supervisor == nil || c.supervisor.currentState() != csRunning {
		c.log("Delay test skipped: the core is not running.")
		return false
	}
	return c.speedTest.start(c.supervisor.api)
}

func (c *controller) speedTestRunning() bool {
	return c.speedTest.isRunning()
}

func (c *controller) delayLabelSuffix(name string) string {
	return c.delayCache.labelSuffix(name)
}

func (c *controller) setClashMode(mode string) bool {
	return c.supervisor.requestSetMode(mode)
}

func (c *controller) enableSystemProxy() bool {
	return enableSystemProxy(c.cfg.ProxyHost, c.cfg.ProxyPort, c.cfg.ProxyIsSocks)
}

func (c *controller) disableSystemProxy() bool {
	return disableSystemProxy()
}

func (c *controller) startCore(useTun bool) {
	if !c.canUseTun() {
		useTun = false
	}
	c.isTunActive = useTun

	// A new core instance has its own outbounds and Clash API, so results
	// from the previous instance must not survive into its menus.
	c.speedTest.cancelRound()
	c.delayCache.reset()

	if useTun {
		if removed := removeStaleWintunAdapters(); removed > 0 {
			c.log(fmt.Sprintf("Removed %d stale Wintun adapter(s).", removed))
		}
	}

	configText := c.cfg.ConfigWithoutTun
	if useTun {
		configText = c.cfg.ConfigWithTun
	}
	c.supervisor.requestStart(configText)
}

func (c *controller) canUseTun() bool {
	return c.cfg.HasTun && c.isElevated
}

func (c *controller) dashboardURL() string {
	return c.cfg.ClashAPI.DashboardURL(c.coreKind)
}

func (c *controller) homepageURL() string {
	switch c.coreKind {
	case coreMihomo:
		return "https://github.com/MetaCubeX/mihomo"
	case coreConcord:
		return "https://github.com/concord-net/concord"
	case coreXray:
		return "https://github.com/XTLS/Xray-core"
	}
	return "https://github.com/sagernet/sing-box"
}

func (c *controller) menuVersionLabel() string {
	if c.coreVersion == "" {
		return "版本未知"
	}
	if c.coreKind == coreMihomo {
		return "mihomo " + c.coreVersion
	}
	if c.coreKind == coreConcord {
		return "concord " + c.coreVersion
	}
	if c.coreKind == coreXray {
		return "xray " + c.coreVersion
	}
	return c.coreVersion
}

func (c *controller) shutdown() bool {
	c.mu.Lock()
	if c.shutdownCompleted {
		c.mu.Unlock()
		return true
	}
	needRequest := !c.shutdownRequested
	c.shutdownRequested = true
	c.mu.Unlock()

	if needRequest {
		c.requestShutdownWorkers()
	}

	c.mu.Lock()
	completed := c.shutdownCompleted
	c.mu.Unlock()
	return completed
}

func (c *controller) stopForShutdown() {
	c.mu.Lock()
	if c.shutdownCompleted {
		c.mu.Unlock()
		return
	}
	c.shutdownRequested = true
	c.mu.Unlock()

	c.speedTest.cancelRound()
	if c.supervisor != nil {
		c.supervisor.stop()
	}
	c.completeShutdown()
}

func (c *controller) requestShutdownWorkers() {
	go func() {
		if c.supervisor != nil {
			c.supervisor.stop()
		}
		c.completeShutdown()
	}()
}

func (c *controller) completeShutdown() {
	c.mu.Lock()
	if c.shutdownCompleted {
		c.mu.Unlock()
		return
	}
	c.shutdownCompleted = true
	c.mu.Unlock()

	if c.logger != nil {
		c.logger.close()
	}
	c.postCanClose()
}

func (c *controller) postCanClose() {
	c.mu.Lock()
	hwnd := c.notifyHwnd
	c.mu.Unlock()

	if hwnd == 0 {
		return
	}
	if r, _, _ := pIsWindow.Call(hwnd); r == 0 {
		return
	}
	postMessage(hwnd, wmControllerCanClose, 0, 0)
}

func (c *controller) destroy() {
	c.mu.Lock()
	c.destroying = true
	alreadyRequested := c.shutdownRequested
	c.mu.Unlock()

	// Shutdown workers are already running (normal exit or the close
	// watchdog); waiting here could hang the process indefinitely.
	if alreadyRequested {
		return
	}
	c.stopForShutdown()
}

func (c *controller) log(message string) {
	c.logger.log("App", message)
}
