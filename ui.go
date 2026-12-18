package main

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	mainWindowClass = "drover-main"
	wmAppDispatch   = wmApp + 2
	trayIconID      = 1

	// The core gets up to ~16s to stop gracefully; force the exit afterwards
	// so a stuck supervisor cannot leave an invisible process behind.
	shutdownWatchdogDelay = 30 * time.Second

	ninBalloonUserClick = 0x0405
)

type mainUI struct {
	c            *controller
	hwnd         uintptr
	startupFlags appFlags

	hIcon          uintptr
	hIconLarge     uintptr
	taskbarCreated uint32
	trayAdded      bool

	isTunActive         bool
	isSystemProxyActive bool
	closePending        bool
	tunBusy             bool
	lastToggleTick      uint32

	autostartState autostartState
	autostartBusy  bool

	settings           *settingsDialog
	settingsOpening    bool
	settingsClosed     bool
	settingsClosedTick uint32

	lastRequestID int
	pending       map[int]selectorAction
	menuActions   map[uint32]selectorAction
	menuModes     []string

	opsMu     sync.Mutex
	ops       []func()
	opsQueued bool
}

var mainWindowProc = windows.NewCallback(mainWndProcFunc)

func mainWndProcFunc(hwnd, msg, wparam, lparam uintptr) uintptr {
	if u := lookupMainWindow(hwnd); u != nil {
		return u.handleMessage(hwnd, msg, wparam, lparam)
	}

	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

func newMainUI(c *controller, flags appFlags) (*mainUI, error) {
	u := &mainUI{
		c:            c,
		startupFlags: flags,
		tunBusy:      true,
		pending:      map[int]selectorAction{},
		menuActions:  map[uint32]selectorAction{},
	}

	hInstance := getModuleHandle()
	cursor, _, _ := pLoadCursorW.Call(0, idcArrow)
	u.hIconLarge = loadApplicationIcon(getSystemMetric(smCXIcon), getSystemMetric(smCYIcon))
	smallX := getSystemMetric(smCXSmIcon)
	smallY := getSystemMetric(smCYSmIcon)
	if smallX <= 0 {
		smallX = 16
	}
	if smallY <= 0 {
		smallY = 16
	}
	u.hIcon = loadEmbeddedIcon(iconData, smallX, smallY)
	if u.hIcon == 0 {
		u.hIcon = loadApplicationIcon(smallX, smallY)
	}

	wc := wndClassEx{
		Style:         0,
		LpfnWndProc:   mainWindowProc,
		HInstance:     hInstance,
		HIcon:         u.hIconLarge,
		HCursor:       cursor,
		HbrBackground: 0,
		LpszClassName: utf16Ptr(mainWindowClass),
		HIconSm:       u.hIcon,
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))

	atom, _, _ := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	runtime.KeepAlive(&wc)
	if atom == 0 {
		if err := windows.GetLastError(); err != windows.ERROR_CLASS_ALREADY_EXISTS {
			return nil, fmt.Errorf("Failed to register main window class: %s", err.Error())
		}
	}

	// The window is hidden; an empty title keeps screen readers from
	// announcing the product name when the tray menu takes the foreground.
	hwnd := createWindowEx(0, mainWindowClass, "", wsPopup, 0, 0, 0, 0, 0, 0, hInstance, 0)
	if hwnd == 0 {
		return nil, errors.New("Failed to create main window.")
	}
	u.hwnd = hwnd
	registerMainWindow(hwnd, u)

	created, _, _ := pRegisterWindowMsg.Call(uintptr(unsafe.Pointer(utf16Ptr("TaskbarCreated"))))
	u.taskbarCreated = uint32(created)
	if u.taskbarCreated != 0 {
		pChangeMessageFilter.Call(hwnd, uintptr(u.taskbarCreated), msgfltAllow, 0)
	}

	u.initAutostart()
	return u, nil
}

func (u *mainUI) initController() {
	u.c.setNotifyHandle(u.hwnd)
	u.isTunActive = u.c.isTunActive

	if u.c.systemProxyEnabled() {
		u.toggleSystemProxy(true, false, false)
	}

	u.updateTrayIcon()
	u.addTrayIcon()

	u.c.setOnEvent(u.handleControllerEvent)
}

func (u *mainUI) run() {
	var msg winMsg
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if u.settings != nil && u.settings.hwnd != 0 {
			if r2, _, _ := pIsDialogMessageW.Call(u.settings.hwnd, uintptr(unsafe.Pointer(&msg))); r2 != 0 {
				continue
			}
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (u *mainUI) post(fn func()) {
	if u.hwnd == 0 {
		return
	}
	u.opsMu.Lock()
	u.ops = append(u.ops, fn)
	queued := u.opsQueued
	u.opsQueued = true
	u.opsMu.Unlock()
	// One in-flight message is enough: drainPosted flushes the whole queue.
	if !queued {
		postMessage(u.hwnd, wmAppDispatch, 0, 0)
	}
}

func (u *mainUI) drainPosted() {
	for {
		u.opsMu.Lock()
		ops := u.ops
		u.ops = nil
		// Clear the flag before running the ops so posts made while they run
		// deliver a fresh message.
		u.opsQueued = false
		u.opsMu.Unlock()
		if len(ops) == 0 {
			return
		}
		for _, fn := range ops {
			fn()
		}
	}
}

func (u *mainUI) handleMessage(hwnd, msg, wparam, lparam uintptr) uintptr {
	if u.taskbarCreated != 0 && msg == uintptr(u.taskbarCreated) {
		u.trayAdded = false
		if !u.closePending {
			u.addTrayIcon()
		}
		return 0
	}

	switch uint32(msg) {
	case wmAppDispatch:
		u.drainPosted()
		return 0

	case wmAppTray:
		u.handleTray(wparam, lparam)
		return 0

	case wmControllerCanClose:
		if u.closePending {
			pEndMenu.Call()
			postMessage(hwnd, wmClose, 0, 0)
		}
		return 0

	case wmQueryEndSession:
		return 1

	case wmEndSession:
		if wparam != 0 {
			u.endSession()
		}
		return 0

	case wmClose:
		u.handleClose()
		return 0

	case wmDestroy:
		u.cleanup()
		pPostQuitMessage.Call(0)
		return 0

	case wmNcDestroy:
		unregisterMainWindow(hwnd)
	}

	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

func (u *mainUI) cleanup() {
	u.removeTrayIcon()
	// Destroy each distinct icon handle once.
	destroyed := make(map[uintptr]bool)
	for _, icon := range []uintptr{u.hIcon, u.hIconLarge} {
		if icon != 0 && !destroyed[icon] {
			destroyed[icon] = true
			pDestroyIcon.Call(icon)
		}
	}
	u.hIcon = 0
	u.hIconLarge = 0
}

// --- Tray icon -----------------------------------------------------------

func (u *mainUI) tunActive() bool {
	return u.isTunActive && u.c != nil && u.c.supervisor != nil && u.c.supervisor.currentState() == csRunning
}

// trayTip reports the proxying that is actually in effect. The full product
// name is shown while idle; with an active mode the config file name and the
// modes are shown. TUN only counts while the core runs the TUN config, so a
// failed or pending start never leaves a stale mode on display.
func (u *mainUI) trayTip() string {
	tun := u.tunActive()

	status := ""
	switch {
	case tun && u.isSystemProxyActive:
		status = "虚拟网卡和系统代理"
	case tun:
		status = "虚拟网卡"
	case u.isSystemProxyActive:
		status = "系统代理"
	}
	if status == "" {
		return appTitle
	}
	return u.c.configName + "·" + status
}

func (u *mainUI) addTrayIcon() {
	if u.hwnd == 0 {
		return
	}

	var nid notifyIconData
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = u.hwnd
	nid.UID = trayIconID
	nid.UFlags = nifMessage | nifIcon | nifTip | nifShowTip
	nid.UCallbackMessage = wmAppTray
	nid.HIcon = u.hIcon
	copyToUTF16Array(nid.SzTip[:], u.trayTip())

	r, _, _ := pShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if r == 0 {
		// Explorer may still hold a previous icon for this window after a
		// taskbar restart, which makes NIM_ADD fail. Clear it and retry so the
		// icon and u.trayAdded never disagree.
		pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		r, _, _ = pShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	}
	if r == 0 {
		return
	}
	u.trayAdded = true

	nid.UVersion = notifyVer4
	pShellNotifyIconW.Call(nimSetVersion, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

func (u *mainUI) updateTrayIcon() {
	if !u.trayAdded {
		return
	}

	var nid notifyIconData
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = u.hwnd
	nid.UID = trayIconID
	nid.UFlags = nifIcon | nifTip | nifShowTip
	nid.HIcon = u.hIcon
	copyToUTF16Array(nid.SzTip[:], u.trayTip())
	pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

func (u *mainUI) removeTrayIcon() {
	if u.hwnd == 0 || !u.trayAdded {
		return
	}

	var nid notifyIconData
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = u.hwnd
	nid.UID = trayIconID
	for attempt := 0; ; attempt++ {
		r, _, _ := pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		if r != 0 || attempt >= 2 {
			break
		}
		// The shell rejects deletion while it is busy; retry briefly so the
		// icon is not left behind once the process is gone.
		time.Sleep(50 * time.Millisecond)
	}
	runtime.KeepAlive(&nid)
	u.trayAdded = false
}

func (u *mainUI) showBalloon(text, title string, flags uint32, timeout int) {
	if !u.trayAdded || text == "" {
		return
	}
	if flags == niifError && title == "" {
		title = "Error"
	}

	var nid notifyIconData
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = u.hwnd
	nid.UID = trayIconID
	nid.UFlags = nifInfo
	copyToUTF16Array(nid.SzInfo[:], text)
	copyToUTF16Array(nid.SzInfoTitle[:], title)
	nid.DwInfoFlags = flags
	pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

func (u *mainUI) handleTray(wparam, lparam uintptr) {
	event := loword(lparam)
	// NOTIFYICON_VERSION_4 delivers the legacy mouse messages alongside the
	// semantic notifications; handling both would run every action twice.
	switch event {
	case wmContextMenu:
		u.showTrayMenu()
	case ninSelect, ninKeySelect:
		u.toggleProxyMode()
	case ninBalloonUserClick:
		u.showSettings()
	}
}

// --- Actions -------------------------------------------------------------

func (u *mainUI) requestClose() {
	postMessage(u.hwnd, wmClose, 0, 0)
}

func (u *mainUI) restartApp() {
	if u.closePending {
		return
	}

	flags := appFlags(1 << afRestart)
	if u.isTunActive {
		flags |= 1 << afTun
	}

	if launchSelf(flagsToCmdLine(flags), u.hwnd, isProcessElevated()) {
		u.requestClose()
	}
}

func (u *mainUI) toggleSystemProxy(enable, updateIcon, persist bool) {
	if enable && u.closePending {
		return
	}

	// Track what Windows actually applied, not what was requested, so the
	// tooltip and menu never claim a state the system is not in.
	if enable {
		u.isSystemProxyActive = u.c.enableSystemProxy()
	} else {
		u.isSystemProxyActive = !u.c.disableSystemProxy()
	}
	if persist {
		u.c.storeSystemProxy(u.isSystemProxyActive)
	}
	if updateIcon {
		u.updateTrayIcon()
	}
}

func (u *mainUI) toggleTunDisplay(active, updateIcon bool) {
	u.isTunActive = active
	if updateIcon {
		u.updateTrayIcon()
	}
}

func (u *mainUI) toggleTun(enable bool) {
	if enable && u.closePending {
		return
	}

	if !isProcessElevated() {
		u.c.storeTun(enable)
		flags := appFlags(1<<afTun | 1<<afRestart)
		if launchSelf(flagsToCmdLine(flags), u.hwnd, true) {
			u.requestClose()
		}
		return
	}

	// Turning TUN on only takes effect after the core restarts; the tray is
	// updated from the running state instead of the request.
	u.toggleTunDisplay(enable, !enable)
	u.tunBusy = true
	u.c.storeTun(enable)
	u.c.startCore(enable)
}

// toggleProxyMode swaps the active mode on a tray click: TUN gives way to
// the system proxy and vice versa. From idle the system proxy is enabled.
func (u *mainUI) toggleProxyMode() {
	if u.closePending || u.tunBusy {
		return
	}
	// Screen readers can deliver one Enter as two identical NIN_KEYSELECT
	// notifications ~16ms apart (measured); coalesce activations in a burst.
	now := getTickCount()
	if now-u.lastToggleTick < 300 {
		return
	}
	u.lastToggleTick = now
	switch {
	case u.tunActive():
		u.toggleTun(false)
		u.toggleSystemProxy(true, true, true)
	case u.isSystemProxyActive && u.c.cfg.HasTun:
		// Persist the proxy state before toggleTun: it may relaunch elevated
		// and exit, and the new instance reads the stored options.
		u.toggleSystemProxy(false, true, true)
		u.toggleTun(true)
	default:
		u.toggleSystemProxy(!u.isSystemProxyActive, true, true)
	}
}

func (u *mainUI) editSelector(action selectorAction) {
	u.lastRequestID++
	requestID := u.lastRequestID

	if u.c.editSelector(action.SelectorIndex, action.OutboundIndex, requestID) {
		u.pending[requestID] = action
	}
}

func (u *mainUI) selectMode(mode string) {
	if strings.EqualFold(mode, u.c.clashMode) {
		return
	}
	u.c.setClashMode(mode)
}

func (u *mainUI) handleControllerEvent(event controllerEvent) {
	switch event.Kind {
	case cevError:
		u.tunBusy = false
		u.updateTrayIcon()
		u.showBalloon(event.Msg, "", niifError, 10000)

	case cevRunning:
		u.tunBusy = false
		u.toggleTunDisplay(u.c.isTunActive, true)

	case cevClashModes:
		// The mode submenu is rebuilt on every open.

	case cevCoreEvent:
		if event.CoreEvent.Kind == cekSelectorDone {
			delete(u.pending, event.CoreEvent.RequestID)
		}
	}
}

// --- Autostart -----------------------------------------------------------

func (u *mainUI) initAutostart() {
	u.autostartState = asUnknown

	action := aaCheck
	if u.startupFlags.has(afAutostartEnable) {
		action = aaEnable
	} else if u.startupFlags.has(afAutostartDisable) {
		action = aaDisable
	}
	u.startAutostart(action)
}

func (u *mainUI) startAutostart(action autostartAction) {
	u.autostartBusy = true
	runAutostart(action, func(result autostartResult) {
		u.post(func() { u.applyAutostartResult(result) })
	})
}

func (u *mainUI) applyAutostartResult(result autostartResult) {
	u.autostartBusy = false
	u.autostartState = result.State

	if !result.Success && result.Action != aaCheck {
		u.showBalloon(result.ErrorMsg, "", niifError, 10000)
	}
}

func (u *mainUI) toggleAutostart() {
	if u.closePending {
		return
	}

	action := aaEnable
	flag := appFlag(afAutostartEnable)
	if u.autostartState == asEnabled {
		action = aaDisable
		flag = afAutostartDisable
	}

	if !isProcessElevated() {
		flags := appFlags(1<<afRestart | 1<<flag)
		if launchSelf(flagsToCmdLine(flags), u.hwnd, true) {
			u.requestClose()
		}
		return
	}

	u.startAutostart(action)
}

// --- Settings window -----------------------------------------------------

func (u *mainUI) showSettings() {
	if u.c == nil || u.closePending {
		return
	}
	if u.settingsClosed && getTickCount()-u.settingsClosedTick < 400 {
		return
	}

	if u.settings != nil {
		u.settings.showAgain()
		return
	}
	if u.settingsOpening {
		return
	}

	u.settingsOpening = true
	defer func() { u.settingsOpening = false }()

	settings, err := newSettingsDialog(u.hwnd, false, "")
	if err != nil {
		u.showBalloon(err.Error(), "", niifError, 10000)
		return
	}

	u.settings = settings
	settings.onClosed = u.handleSettingsClosed
	settings.show()
}

func (u *mainUI) handleSettingsClosed(settings *settingsDialog) {
	if u.settings == settings {
		u.settings = nil
	}
	u.settingsClosed = true
	u.settingsClosedTick = getTickCount()

	if u.closePending || u.c == nil {
		return
	}
	if settings.result != idOK {
		return
	}
	if settings.restartRequired {
		u.restartApp()
		return
	}
	u.c.setSelectorMenuLayout(settings.selectedLayout)
}

func (u *mainUI) closeSettings() {
	settings := u.settings
	if settings == nil {
		return
	}
	u.settings = nil
	settings.onClosed = nil
	settings.destroy()
}

// --- Shutdown ------------------------------------------------------------

func (u *mainUI) handleClose() {
	if u.closePending {
		if u.c == nil || u.c.shutdown() {
			pDestroyWindow.Call(u.hwnd)
		}
		return
	}

	u.closePending = true
	u.closeSettings()
	u.toggleTunDisplay(false, false)

	if u.isSystemProxyActive {
		u.toggleSystemProxy(false, false, false)
	}

	// Drop the icon before the core stops: Explorer keeps stale icons when the
	// owning window disappears mid-shutdown.
	u.removeTrayIcon()
	u.startShutdownWatchdog()

	if u.c == nil || u.c.shutdown() {
		pDestroyWindow.Call(u.hwnd)
	}
}

func (u *mainUI) endSession() {
	u.closePending = true
	u.closeSettings()
	u.toggleTunDisplay(false, false)

	if u.isSystemProxyActive {
		u.toggleSystemProxy(false, false, false)
	}
	u.removeTrayIcon()
	if u.c != nil {
		// Best effort only: blocking here can trigger the "app is preventing
		// shutdown" prompt. The job object kills the core when this process
		// goes away.
		u.c.shutdown()
	}
}

func (u *mainUI) startShutdownWatchdog() {
	time.AfterFunc(shutdownWatchdogDelay, func() {
		u.post(func() { u.destroyWindow() })
	})
}

// destroyWindow is idempotent; WM_DESTROY removes the tray icon and posts the
// quit message.
func (u *mainUI) destroyWindow() {
	if u.hwnd == 0 {
		return
	}
	if r, _, _ := pIsWindow.Call(u.hwnd); r == 0 {
		return
	}
	pDestroyWindow.Call(u.hwnd)
}

// --- Shell helpers -------------------------------------------------------

func shellOpen(target string) bool {
	if target == "" {
		return false
	}

	var sei shellExecuteInfo
	sei.CbSize = uint32(unsafe.Sizeof(sei))
	sei.FMask = seeMaskNoAsync
	sei.LpVerb = utf16Ptr("open")
	sei.LpFile = utf16Ptr(target)
	sei.NShow = swNormal
	r, _, _ := pShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	runtime.KeepAlive(&sei)
	return r != 0
}
