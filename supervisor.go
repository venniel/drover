package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	maxCaptureBytes     = 8 * 1024
	readerDrainTimeout  = 5 * time.Second
	postKillWait        = time.Second
	gracefulStopTimeout = 10 * time.Second

	// The core runs with <core dir>\config as its data directory, so
	// cache.db and relative config paths (external_ui, ...) stay there.
	coreWorkDirName = "config"

	// Application exit uses a shorter budget: nobody consumes the captured
	// output anymore, and a slow stop only delays the process termination.
	exitStopTimeout  = 3 * time.Second
	exitDrainTimeout = time.Second

	apiCheckDelay         = 500 * time.Millisecond
	apiCheckInterval      = 500 * time.Millisecond
	apiCheckTimeout       = 60 * time.Second
	connectionsFlushLimit = 2 * time.Second
	selectorQueryTimeout  = time.Second
	xraySnapshotTimeout   = time.Second
)

type coreState int32

const (
	csStopped coreState = iota
	csStarting
	csRunning
	csStopping
	csFailed
)

var coreStateNames = [...]string{"Stopped", "Starting", "Running", "Stopping", "Failed"}

type coreEventKind int

const (
	cekState coreEventKind = iota
	cekError
	cekAPIReady
	cekConfigModes
	cekSelectorDone
	cekModeDone
	cekSelectorStates
)

type coreEvent struct {
	Kind           coreEventKind
	State          coreState
	Msg            string
	RequestID      int
	Mode           string
	Modes          []string
	Version        string
	SelectorNow    map[string]string
	SelectorSerial int
}

type selectorTask struct {
	Name  string
	Value string
}

type coreCommandKind int

const (
	cmdNone coreCommandKind = iota
	cmdStart
	cmdStop
	cmdSetSelectors
	cmdSetMode
	cmdQuerySelectorStates
)

var coreCommandNames = [...]string{"None", "Start", "Stop", "SetSelectors", "SetMode", "QuerySelectorStates"}

type coreCommand struct {
	Kind           coreCommandKind
	ConfigText     string
	SelectorTasks  []selectorTask
	RequestID      int
	Mode           string
	SelectorNames  []string
	SelectorSerial int
}

type coreSupervisor struct {
	kind          coreKind
	exePath       string
	externalUI    string
	injectAPI     bool
	fixedModes    []string
	logger        *logger
	api           *coreAPIClient
	xrayAPI       *xrayAPIClient
	xrayProtocols map[string]string
	xrayAPITag    string
	onEvent       func(coreEvent)

	commands chan coreCommand
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once

	state int32
	// Set when the application is exiting, so the core gets a shorter
	// graceful-stop budget than an in-app restart.
	exiting int32

	job        windows.Handle
	cmd        *exec.Cmd
	processID  uint32
	stdinW     *os.File
	reader     *outputReader
	waitCh     chan struct{}
	lastOut    string
	tempConfig string

	apiCheckActive bool
	apiNextCheck   time.Time
	apiDeadline    time.Time
}

func newCoreSupervisor(kind coreKind, exePath, externalUI string, cfg parsedConfig,
	l *logger, onEvent func(coreEvent)) *coreSupervisor {
	s := &coreSupervisor{
		kind:          kind,
		exePath:       exePath,
		externalUI:    externalUI,
		injectAPI:     cfg.InjectAPI,
		fixedModes:    slices.Clone(cfg.FixedModes),
		logger:        l,
		api:           newCoreAPIClient(cfg.ClashAPI, l),
		xrayAPI:       newXrayAPIClient(exePath, cfg.XrayAPI.ConnectAddress(), l),
		xrayProtocols: cfg.XrayOutboundProtocols,
		xrayAPITag:    cfg.XrayAPITag,
		onEvent:       onEvent,
		commands:      make(chan coreCommand, 100),
		stopCh:        make(chan struct{}),
		done:          make(chan struct{}),
	}
	atomic.StoreInt32(&s.state, int32(csStopped))
	go s.run()
	return s
}

func (s *coreSupervisor) currentState() coreState {
	return coreState(atomic.LoadInt32(&s.state))
}

func (s *coreSupervisor) run() {
	defer close(s.done)
	s.log("Supervisor started.")

	// Drives the API readiness check only; process exits are received
	// through waitCh below, without polling.
	ticker := time.NewTicker(apiCheckInterval)
	defer ticker.Stop()

	for {
		// Check the stop signal first so a queued command cannot delay an
		// application exit.
		if s.stopping() {
			s.log("Supervisor stopping...")
			s.stopGraceful()
			s.log("Supervisor stopped.")
			return
		}

		s.checkAPIStatus()

		select {
		case <-s.stopCh:
			// Handled at the top of the next iteration.
		case cmd := <-s.commands:
			s.handleCommand(cmd)
		case <-s.waitCh:
			// nil while no process is running, so the case never fires then.
			s.handleUnexpectedExit()
		case <-ticker.C:
		}
	}
}

func (s *coreSupervisor) stopping() bool {
	select {
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

func (s *coreSupervisor) requestStart(configText string) {
	s.post(coreCommand{Kind: cmdStart, ConfigText: configText})
}

func (s *coreSupervisor) requestStop() {
	s.post(coreCommand{Kind: cmdStop})
}

func (s *coreSupervisor) requestSetSelectors(tasks []selectorTask, requestID int) bool {
	return s.post(coreCommand{Kind: cmdSetSelectors, SelectorTasks: tasks, RequestID: requestID})
}

func (s *coreSupervisor) requestSetMode(mode string) bool {
	return s.post(coreCommand{Kind: cmdSetMode, Mode: mode})
}

func (s *coreSupervisor) requestQuerySelectorStates(names []string, serial int) bool {
	return s.post(coreCommand{Kind: cmdQuerySelectorStates, SelectorNames: names, SelectorSerial: serial})
}

func (s *coreSupervisor) post(cmd coreCommand) bool {
	select {
	case s.commands <- cmd:
		return true
	case <-s.stopCh:
		return false
	}
}

func (s *coreSupervisor) stop() {
	atomic.StoreInt32(&s.exiting, 1)
	s.stopOnce.Do(func() { close(s.stopCh) })
	<-s.done
}

func (s *coreSupervisor) stopTimeouts() (graceful, drain time.Duration) {
	if atomic.LoadInt32(&s.exiting) != 0 {
		return exitStopTimeout, exitDrainTimeout
	}
	return gracefulStopTimeout, readerDrainTimeout
}

func (s *coreSupervisor) handleCommand(cmd coreCommand) {
	s.log(fmt.Sprintf("Command: %s.", coreCommandNames[cmd.Kind]))

	switch cmd.Kind {
	case cmdStart:
		s.doStart(cmd.ConfigText)
	case cmdStop:
		s.stopGraceful()
	case cmdSetSelectors:
		s.doSetSelectors(cmd.SelectorTasks, cmd.RequestID)
	case cmdSetMode:
		s.doSetMode(cmd.Mode)
	case cmdQuerySelectorStates:
		s.doQuerySelectorStates(cmd.SelectorNames, cmd.SelectorSerial)
	}
}

func (s *coreSupervisor) doStart(configText string) {
	s.stopGraceful()
	s.lastOut = ""
	s.setStateAndNotify(csStarting, "")

	if err := s.startProcess(configText); err != nil {
		s.cleanupProcess()
		s.setStateAndNotify(csFailed, s.buildFailureMessage(err.Error(), s.lastOut))
		return
	}

	s.log(fmt.Sprintf("Process created, PID: %d.", s.processID))
	s.setStateAndNotify(csRunning, "")
	s.initAPICheck()
}

// workDir returns the core's working directory, creating it when missing.
// Falls back to the executable folder if the folder cannot be created.
func (s *coreSupervisor) workDir() string {
	coreDir := filepath.Dir(s.exePath)
	workDir := filepath.Join(coreDir, coreWorkDirName)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		s.log("Failed to create core data directory, using the core directory. " + err.Error())
		return coreDir
	}
	return workDir
}

func (s *coreSupervisor) startProcess(configText string) error {
	if !fileExists(s.exePath) {
		return fmt.Errorf("%s executable not found.", s.kind.String())
	}
	if s.kind == coreMihomo {
		return s.startMihomoProcess(configText)
	}
	if s.kind == coreConcord {
		return s.startConcordProcess(configText)
	}
	if s.kind == coreXray {
		return s.startXrayProcess(configText)
	}
	return s.startSingBoxProcess(configText)
}

func (s *coreSupervisor) newJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("CreateJobObject failed: %v", err)
	}

	var jobInfo windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	jobInfo.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&jobInfo)), uint32(unsafe.Sizeof(jobInfo))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("SetInformationJobObject failed: %v", err)
	}
	return job, nil
}

func (s *coreSupervisor) attachProcess(cmd *exec.Cmd, job windows.Handle, outR *os.File) error {
	processHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("OpenProcess failed: %v", err)
	}
	assignErr := windows.AssignProcessToJobObject(job, processHandle)
	_ = windows.CloseHandle(processHandle)
	if assignErr != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("AssignProcessToJobObject failed: %v", assignErr)
	}

	s.job = job
	s.cmd = cmd
	s.processID = uint32(cmd.Process.Pid)
	s.waitCh = make(chan struct{}, 1)
	go func(c *exec.Cmd, ch chan struct{}) {
		_ = c.Wait()
		ch <- struct{}{}
	}(cmd, s.waitCh)
	s.reader = startOutputReader(outR)
	return nil
}

func (s *coreSupervisor) startSingBoxProcess(configText string) error {
	job, err := s.newJob()
	if err != nil {
		return err
	}
	closeJob := true
	defer func() {
		if closeJob {
			_ = windows.CloseHandle(job)
		}
	}()

	inR, inW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("CreatePipe (stdin) failed: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return fmt.Errorf("CreatePipe (output) failed: %v", err)
	}

	cmd := exec.Command(s.exePath, "--disable-color", "run", "-c", "stdin")
	cmd.Dir = s.workDir()
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_CONSOLE | windows.CREATE_NEW_PROCESS_GROUP,
	}

	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return fmt.Errorf("CreateProcess failed: %v", err)
	}

	_ = inR.Close()
	_ = outW.Close()

	if err := s.attachProcess(cmd, job, outR); err != nil {
		_ = inW.Close()
		_ = outR.Close()
		return err
	}
	closeJob = false

	if _, err := inW.Write([]byte(configText)); err != nil {
		return fmt.Errorf("WriteFile (stdin) failed: %v", err)
	}
	_ = inW.Close()
	s.stdinW = nil

	return nil
}

func (s *coreSupervisor) startMihomoProcess(configText string) error {
	tempPath, err := writeTempConfig(configText, ".yaml")
	if err != nil {
		return err
	}
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tempPath)
		}
	}()

	job, err := s.newJob()
	if err != nil {
		return err
	}
	closeJob := true
	defer func() {
		if closeJob {
			_ = windows.CloseHandle(job)
		}
	}()

	outR, outW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("CreatePipe (output) failed: %v", err)
	}

	homeDir := filepath.Join(filepath.Dir(s.exePath), coreWorkDirName)
	args := []string{"-f", tempPath, "-d", homeDir}
	if s.externalUI != "" {
		args = append(args, "-ext-ui", s.externalUI)
	}
	if s.injectAPI {
		args = append(args, "-ext-ctl", s.api.cfg.ExternalController)
		if s.api.cfg.Secret != "" {
			args = append(args, "-secret", s.api.cfg.Secret)
		}
	}

	cmd := exec.Command(s.exePath, args...)
	cmd.Dir = homeDir
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_CONSOLE | windows.CREATE_NEW_PROCESS_GROUP,
	}

	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return fmt.Errorf("CreateProcess failed: %v", err)
	}
	_ = outW.Close()

	if err := s.attachProcess(cmd, job, outR); err != nil {
		_ = outR.Close()
		return err
	}
	closeJob = false
	removeTemp = false
	s.tempConfig = tempPath
	return nil
}

func (s *coreSupervisor) startConcordProcess(configText string) error {
	tempPath, err := writeTempConfig(configText, ".yaml")
	if err != nil {
		return err
	}
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tempPath)
		}
	}()

	job, err := s.newJob()
	if err != nil {
		return err
	}
	closeJob := true
	defer func() {
		if closeJob {
			_ = windows.CloseHandle(job)
		}
	}()

	outR, outW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("CreatePipe (output) failed: %v", err)
	}

	homeDir := filepath.Join(filepath.Dir(s.exePath), coreWorkDirName)
	cmd := exec.Command(s.exePath, "run", "-c", tempPath, "-d", homeDir)
	cmd.Dir = homeDir
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
		// CREATE_NEW_PROCESS_GROUP disables CTRL+C for the new group, and
		// concord's Windows build only handles CTRL_C_EVENT. It gets its own
		// console instead, so CTRL+C stays enabled; sendGracefulSignal
		// attaches to that console and ignores CTRL+C in this process.
		CreationFlags: windows.CREATE_NEW_CONSOLE,
	}

	// A parent that inherited "ignore CTRL+C" passes that flag to the new
	// console process. Concord relies on CTRL_C_EVENT, so clear it before
	// creating the process; sendGracefulSignal sets it again while signalling.
	pSetConsoleCtrlHandler.Call(0, 0)
	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return fmt.Errorf("CreateProcess failed: %v", err)
	}
	_ = outW.Close()

	if err := s.attachProcess(cmd, job, outR); err != nil {
		_ = outR.Close()
		return err
	}
	closeJob = false
	removeTemp = false
	s.tempConfig = tempPath
	return nil
}

func (s *coreSupervisor) startXrayProcess(configText string) error {
	tempPath, err := writeTempConfig(configText, ".json")
	if err != nil {
		return err
	}
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tempPath)
		}
	}()

	job, err := s.newJob()
	if err != nil {
		return err
	}
	closeJob := true
	defer func() {
		if closeJob {
			_ = windows.CloseHandle(job)
		}
	}()

	outR, outW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("CreatePipe (output) failed: %v", err)
	}

	cmd := exec.Command(s.exePath, "run", "-c", tempPath)
	cmd.Dir = s.workDir()
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_CONSOLE | windows.CREATE_NEW_PROCESS_GROUP,
	}

	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return fmt.Errorf("CreateProcess failed: %v", err)
	}
	_ = outW.Close()

	if err := s.attachProcess(cmd, job, outR); err != nil {
		_ = outR.Close()
		return err
	}
	closeJob = false
	removeTemp = false
	s.tempConfig = tempPath
	return nil
}

func writeTempConfig(configText, ext string) (string, error) {
	file, err := os.CreateTemp("", "drover-*"+ext)
	if err != nil {
		return "", fmt.Errorf("Failed to create a temporary configuration file: %v", err)
	}
	path := file.Name()
	if _, err := file.WriteString(configText); err != nil {
		file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("Failed to write the temporary configuration file: %v", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("Failed to write the temporary configuration file: %v", err)
	}
	return path, nil
}

func (s *coreSupervisor) sendGracefulSignal(processID uint32) bool {
	pFreeConsole.Call()
	if r, _, err := pAttachConsole.Call(uintptr(processID)); r == 0 {
		s.log("AttachConsole failed. " + err.Error())
		return false
	}
	defer pFreeConsole.Call()

	pSetConsoleCtrlHandler.Call(0, 1)
	ctrlEvent := uint32(windows.CTRL_BREAK_EVENT)
	groupID := processID
	if s.kind == coreConcord {
		// Concord's Windows process only listens for CTRL_C_EVENT. CTRL_C
		// cannot target a process group, so it goes to the console and the
		// handler above keeps this process from reacting to it.
		ctrlEvent = windows.CTRL_C_EVENT
		groupID = 0
	}
	err := windows.GenerateConsoleCtrlEvent(ctrlEvent, groupID)
	time.Sleep(10 * time.Millisecond)
	pSetConsoleCtrlHandler.Call(0, 0)
	if err != nil {
		s.log("GenerateConsoleCtrlEvent failed. " + err.Error())
		return false
	}
	return true
}

func (s *coreSupervisor) stopGraceful() {
	if s.cmd == nil {
		return
	}
	gracefulTimeout, _ := s.stopTimeouts()
	started := time.Now()
	s.setStateAndNotify(csStopping, "")

	kill := true
	sent := s.sendGracefulSignal(s.processID)
	if sent {
		s.log("Graceful shutdown signal sent.")
		select {
		case <-s.waitCh:
			kill = false
		case <-time.After(gracefulTimeout):
		}
	}

	elapsed := time.Since(started).Round(time.Millisecond)
	if kill {
		if sent {
			s.log(fmt.Sprintf("Graceful shutdown timed out after %s, forcing termination.", elapsed))
		} else {
			s.log("Graceful shutdown signal could not be delivered, forcing termination.")
		}
		_ = s.cmd.Process.Kill()
		select {
		case <-s.waitCh:
		case <-time.After(postKillWait):
			s.log("Process did not report exit after termination.")
		}
	} else {
		s.log(fmt.Sprintf("Graceful shutdown complete in %s.", elapsed))
	}

	s.cleanupProcess()
	s.setStateAndNotify(csStopped, "")
}

// handleUnexpectedExit runs when the core exits on its own. cleanupProcess
// clears waitCh, so a notification left over from a stopped run is ignored.
func (s *coreSupervisor) handleUnexpectedExit() {
	if s.cmd == nil {
		return
	}
	s.cleanupProcess()
	s.setStateAndNotify(csFailed, s.buildFailureMessage(s.kind.String()+" process exited unexpectedly.", s.lastOut))
}

func (s *coreSupervisor) cleanupProcess() {
	if s.job != 0 {
		_ = windows.CloseHandle(s.job)
		s.job = 0
	}

	s.processID = 0
	s.cmd = nil
	s.waitCh = nil

	if s.stdinW != nil {
		_ = s.stdinW.Close()
		s.stdinW = nil
	}

	if s.reader != nil {
		_, drainTimeout := s.stopTimeouts()
		output, drained := s.reader.drain(drainTimeout)
		s.lastOut = output
		if !drained {
			s.log("Output reader still blocked; leaking it to keep supervisor responsive.")
		}
		s.reader = nil
	}

	if s.tempConfig != "" {
		_ = os.Remove(s.tempConfig)
		s.tempConfig = ""
	}
}

// --- Clash API queries and commands ---------------------------------------

func (s *coreSupervisor) apiIsConfigured() bool {
	if s.kind == coreXray {
		return s.xrayAPI.isConfigured()
	}
	return s.api.isConfigured()
}

func (s *coreSupervisor) initAPICheck() {
	if !s.apiIsConfigured() {
		s.apiCheckActive = false
		return
	}

	now := time.Now()
	s.apiCheckActive = true
	s.apiNextCheck = now.Add(apiCheckDelay)
	s.apiDeadline = now.Add(apiCheckTimeout)
}

func (s *coreSupervisor) checkAPIStatus() {
	if !s.apiCheckActive {
		return
	}
	if s.cmd == nil {
		s.apiCheckActive = false
		return
	}

	now := time.Now()
	if now.Before(s.apiNextCheck) {
		return
	}
	if !now.Before(s.apiDeadline) {
		s.log("API check timeout, stopping checks.")
		s.apiCheckActive = false
		return
	}
	s.apiNextCheck = now.Add(apiCheckInterval)

	if s.kind == coreXray {
		if version, ready := s.xrayAPI.checkReady(time.Second); ready {
			s.log("API ready.")
			s.apiCheckActive = false
			s.notifyEvent(coreEvent{Kind: cekAPIReady, Version: version})
		}
		return
	}

	if version, ready := s.api.checkReady(); ready {
		s.log("API ready.")
		s.apiCheckActive = false
		s.notifyEvent(coreEvent{Kind: cekAPIReady, Version: version})
		s.doQueryConfig()
	}
}

func (s *coreSupervisor) doQueryConfig() {
	if s.kind == coreXray {
		// Xray has no Clash-style routing modes.
		return
	}
	text, err := s.api.request("GET", "/configs", "", time.Second)
	if err != nil {
		s.log("Config query failed. " + err.Error())
		return
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(text), &obj); err != nil || obj == nil {
		return
	}

	event := coreEvent{Kind: cekConfigModes}
	if mode, ok := obj["mode"].(string); ok {
		event.Mode = mode
	}
	if len(s.fixedModes) > 0 {
		event.Modes = slices.Clone(s.fixedModes)
	} else if list, ok := obj["mode-list"].([]any); ok {
		modes := make([]string, 0, len(list))
		for _, item := range list {
			if mode, ok := item.(string); ok {
				modes = append(modes, mode)
			}
		}
		event.Modes = modes
	}

	s.log(fmt.Sprintf("Clash mode: %s, available modes: %d.", event.Mode, len(event.Modes)))
	s.notifyEvent(event)
}

func (s *coreSupervisor) doSetMode(mode string) {
	if s.kind == coreXray {
		return
	}
	body, _ := json.Marshal(map[string]string{"mode": mode})
	if _, err := s.api.request("PATCH", "/configs", string(body), time.Second); err != nil {
		s.notifyEvent(coreEvent{Kind: cekError, Msg: "Failed to switch mode. " + err.Error()})
		return
	}
	s.notifyEvent(coreEvent{Kind: cekModeDone, Mode: mode})
}

func (s *coreSupervisor) doQuerySelectorStates(names []string, serial int) {
	states := make(map[string]string, len(names))

	if s.kind == coreXray {
		if len(names) > 0 {
			if infos, err := s.xrayAPI.getBalancers(names, selectorQueryTimeout); err == nil {
				for _, name := range names {
					if info, ok := infos[name]; ok {
						states[name] = info.Override
					}
				}
			}
		}
		s.notifyEvent(coreEvent{Kind: cekSelectorStates, SelectorNow: states, SelectorSerial: serial})
		return
	}

	text, err := s.api.request("GET", "/proxies", "", selectorQueryTimeout)
	if err != nil {
		// Core is likely unavailable; keep the cached values.
		s.notifyEvent(coreEvent{Kind: cekSelectorStates, SelectorNow: states, SelectorSerial: serial})
		return
	}

	var payload struct {
		Proxies map[string]struct {
			Now string `json:"now"`
		} `json:"proxies"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		s.notifyEvent(coreEvent{Kind: cekSelectorStates, SelectorNow: states, SelectorSerial: serial})
		return
	}

	for _, name := range names {
		if proxy, ok := payload.Proxies[name]; ok && proxy.Now != "" {
			states[name] = proxy.Now
		}
	}
	s.notifyEvent(coreEvent{Kind: cekSelectorStates, SelectorNow: states, SelectorSerial: serial})
}

func (s *coreSupervisor) doSetSelectors(tasks []selectorTask, requestID int) {
	if s.kind == coreXray {
		hasError := false
		for _, task := range tasks {
			if err := s.xrayAPI.overrideBalancer(task.Name, task.Value, time.Second); err != nil {
				hasError = true
				s.log(fmt.Sprintf("Selector update failed for %q. %s", task.Name, err.Error()))
			}
		}
		if hasError {
			s.notifyEvent(coreEvent{Kind: cekError, Msg: "Selector update failed."})
		}
		s.notifyEvent(coreEvent{Kind: cekSelectorDone, RequestID: requestID})
		return
	}

	hasError := false
	for _, task := range tasks {
		body, _ := json.Marshal(map[string]string{"name": task.Value})
		if _, err := s.api.request("PUT", "/proxies/"+url.PathEscape(task.Name), string(body), time.Second); err != nil {
			hasError = true
			s.log(fmt.Sprintf("Selector update failed for %q. %s", task.Name, err.Error()))
		}
	}

	if hasError {
		s.notifyEvent(coreEvent{Kind: cekError, Msg: "Selector update failed."})
	}

	s.notifyEvent(coreEvent{Kind: cekSelectorDone, RequestID: requestID})

	if _, err := s.api.request("DELETE", "/connections", "", connectionsFlushLimit); err != nil {
		s.log("Connections flush failed. " + err.Error())
	}
}

func (s *coreSupervisor) setStateAndNotify(state coreState, msg string) {
	s.log(strings.TrimSpace(fmt.Sprintf("State: %s. %s", coreStateNames[state], msg)))
	atomic.StoreInt32(&s.state, int32(state))
	s.notifyEvent(coreEvent{Kind: cekState, State: state, Msg: msg})
}

func (s *coreSupervisor) notifyEvent(event coreEvent) {
	if s.onEvent != nil {
		s.onEvent(event)
	}
}

func (s *coreSupervisor) buildFailureMessage(base, captured string) string {
	if captured == "" {
		return base
	}
	if critical := extractCriticalError(captured); critical != "" {
		return base + "\r\n" + critical
	}
	return base
}

func (s *coreSupervisor) log(message string) {
	s.logger.log("Core", message)
}

// --- Selector snapshot ----------------------------------------------------

const selectorSnapshotTimeout = 500 * time.Millisecond

type selectorSnapshot struct {
	States  map[string]string
	Members map[string][]string
}

// querySelectorSnapshot reads the current member lists and selections directly
// from the core. It is called on the UI thread right before a menu is built so
// the menu reflects live state on its first open and provider-backed groups
// show their real members.
func (s *coreSupervisor) querySelectorSnapshot(names []string) selectorSnapshot {
	snapshot := selectorSnapshot{
		States:  make(map[string]string, len(names)),
		Members: make(map[string][]string, len(names)),
	}
	if len(names) == 0 {
		return snapshot
	}

	if s.kind == coreXray {
		if !s.xrayAPI.isConfigured() {
			return snapshot
		}
		infos, err := s.xrayAPI.getBalancers(names, xraySnapshotTimeout)
		if err != nil {
			return snapshot
		}
		for _, name := range names {
			info, ok := infos[name]
			if !ok {
				continue
			}
			snapshot.States[name] = info.Override
			if info.Targets != nil {
				members := make([]string, 0, len(info.Targets))
				for _, tag := range info.Targets {
					if s.isSelectableXrayOutbound(tag) {
						members = append(members, tag)
					}
				}
				snapshot.Members[name] = members
			}
		}
		return snapshot
	}

	if !s.api.isConfigured() {
		return snapshot
	}

	text, err := s.api.request("GET", "/proxies", "", selectorSnapshotTimeout)
	if err != nil {
		return snapshot
	}

	var payload struct {
		Proxies map[string]struct {
			All []string `json:"all"`
			Now string   `json:"now"`
		} `json:"proxies"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return snapshot
	}

	for _, name := range names {
		proxy, ok := payload.Proxies[name]
		if !ok {
			continue
		}
		if len(proxy.All) > 0 {
			snapshot.Members[name] = slices.Clone(proxy.All)
		}
		if proxy.Now != "" {
			snapshot.States[name] = proxy.Now
		}
	}
	return snapshot
}

func (s *coreSupervisor) isSelectableXrayOutbound(tag string) bool {
	if tag == "" || tag == s.xrayAPITag {
		return false
	}
	if protocol, ok := s.xrayProtocols[tag]; ok && xraySpecialOutboundProtocols[protocol] {
		return false
	}
	return true
}

// --- Output capture ------------------------------------------------------

type captureBuffer struct {
	mu      sync.Mutex
	data    []byte
	wrapped bool
}

func (b *captureBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(p) >= maxCaptureBytes {
		b.data = append(b.data[:0], p[len(p)-maxCaptureBytes:]...)
		b.wrapped = true
		return len(p), nil
	}

	if len(b.data)+len(p) <= maxCaptureBytes {
		b.data = append(b.data, p...)
	} else {
		keep := maxCaptureBytes - len(p)
		b.data = append(b.data[:0], b.data[len(b.data)-keep:]...)
		b.data = append(b.data, p...)
		b.wrapped = true
	}
	return len(p), nil
}

func (b *captureBuffer) text() string {
	b.mu.Lock()
	snapshot := append([]byte(nil), b.data...)
	wrapped := b.wrapped
	b.mu.Unlock()

	if len(snapshot) == 0 {
		return ""
	}

	endIdx := bytes.LastIndexByte(snapshot, '\n')
	if endIdx < 0 {
		return ""
	}

	startIdx := 0
	if wrapped {
		first := bytes.IndexByte(snapshot[:endIdx+1], '\n')
		if first < 0 {
			return ""
		}
		startIdx = first + 1
		if startIdx > endIdx {
			return ""
		}
	}

	return strings.TrimSpace(string(snapshot[startIdx : endIdx+1]))
}

type outputReader struct {
	file *os.File
	cap  *captureBuffer
	done chan struct{}
}

func startOutputReader(file *os.File) *outputReader {
	r := &outputReader{file: file, cap: &captureBuffer{}, done: make(chan struct{})}
	go func() {
		_, _ = io.Copy(r.cap, file)
		_ = file.Close()
		close(r.done)
	}()
	return r
}

func (r *outputReader) drain(timeout time.Duration) (string, bool) {
	select {
	case <-r.done:
		return r.cap.text(), true
	case <-time.After(timeout):
	}

	_ = windows.CancelIoEx(windows.Handle(r.file.Fd()), nil)
	select {
	case <-r.done:
		return r.cap.text(), true
	case <-time.After(postKillWait):
		return r.cap.text(), false
	}
}

// --- Critical error extraction ------------------------------------------

func stripSingBoxTimestamp(line string) string {
	if len(line) >= 27 && (line[0] == '+' || line[0] == '-') && line[5] == ' ' && line[10] == '-' &&
		line[13] == '-' && line[16] == ' ' && line[19] == ':' && line[22] == ':' && line[25] == ' ' {
		return line[26:]
	}
	return line
}

type logEntryKind int

const (
	lekNone logEntryKind = iota
	lekTrace
	lekDebug
	lekInfo
	lekWarn
	lekError
	lekFatal
	lekPanic
)

var logEntryPrefixes = []struct {
	prefix string
	kind   logEntryKind
}{
	{"TRACE", lekTrace},
	{"DEBUG", lekDebug},
	{"INFO", lekInfo},
	{"WARN", lekWarn},
	{"ERROR", lekError},
	{"FATAL", lekFatal},
	{"PANIC", lekPanic},
}

func classifyLogEntry(line string) logEntryKind {
	if strings.HasPrefix(line, "panic:") {
		return lekPanic
	}
	if strings.HasPrefix(line, "fatal error:") {
		return lekFatal
	}

	rest := stripSingBoxTimestamp(line)
	for _, entry := range logEntryPrefixes {
		if strings.HasPrefix(rest, entry.prefix+"[") || strings.HasPrefix(rest, entry.prefix+" ") {
			return entry.kind
		}
	}
	return lekNone
}

// mihomo uses logrus text output (level=fatal/level=error) and older
// ERRO[/FATA[ levels; sing-box uses timestamped FATAL/PANIC entries; concord
// writes [ERROR]/[FATAL] prefixes and Rust panics.
func isFatalLine(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, "level=fatal") ||
		strings.Contains(lower, "level=panic") ||
		strings.Contains(lower, "panicked at") ||
		strings.HasPrefix(line, "panic:") ||
		strings.HasPrefix(line, "fatal error:") ||
		strings.HasPrefix(line, "FATA[") ||
		strings.HasPrefix(line, "PANIC") ||
		strings.HasPrefix(line, "[ERROR]") ||
		strings.HasPrefix(line, "[FATAL]") ||
		strings.HasPrefix(line, "Failed to start:")
}

func isErrorLine(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, "level=error") ||
		strings.HasPrefix(line, "ERRO[") ||
		strings.HasPrefix(line, "[ERROR]")
}

func extractCriticalError(captured string) string {
	const maxResultChars = 2000

	if captured == "" {
		return ""
	}

	lines := strings.Split(captured, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}

	build := func(startIdx int, firstLine string) string {
		var builder strings.Builder
		builder.WriteString(firstLine)
		for i := startIdx + 1; i < len(lines); i++ {
			builder.WriteString("\r\n")
			builder.WriteString(lines[i])
			if builder.Len() > maxResultChars {
				break
			}
		}
		return builder.String()
	}

	lastIdx := -1
	var lastKind logEntryKind
	for i := len(lines) - 1; i >= 0; i-- {
		lastKind = classifyLogEntry(lines[i])
		if lastKind != lekNone {
			lastIdx = i
			break
		}
	}
	if lastKind == lekFatal || lastKind == lekPanic {
		return build(lastIdx, stripSingBoxTimestamp(lines[lastIdx]))
	}

	lastIdx = -1
	for i := len(lines) - 1; i >= 0; i-- {
		if isFatalLine(lines[i]) {
			lastIdx = i
			break
		}
	}
	if lastIdx < 0 {
		for i := len(lines) - 1; i >= 0; i-- {
			if isErrorLine(lines[i]) {
				lastIdx = i
				break
			}
		}
	}
	if lastIdx < 0 {
		return ""
	}
	return build(lastIdx, lines[lastIdx])
}
