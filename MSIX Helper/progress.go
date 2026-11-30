//go:build windows

// progress.go - small progress window shown during PreLaunch and PostExit (port of StartGUI/StopGUI).
//
// INI setting in the application section:
//
//	Progress=Mouse    (default) next to the mouse pointer, kept inside the work area of that monitor
//	Progress=Center   in the middle of the monitor with the mouse pointer
//	Progress=None     no progress window
//
// Behaviour:
//   - The window only appears when the work takes longer than progressDelay, so a fast start shows nothing.
//   - At start it stays visible until the Target is ready: ready for input, a new window of this package, or
//     the started launcher ended (max. progressMaxIdle), so there is no gap between the click and the window.
//   - It never takes the focus, has no taskbar button, is click-through and always on top.
//   - The icon is the Square44x44Logo of the application from the package (AppxManifest.xml), otherwise the
//     icon of this exe. It is drawn with real transparency (per-pixel alpha) via GDI+, which is part of Windows,
//     so the exe does not grow.
//
// Windows requires a window to be serviced by its own message loop on one OS thread. The window therefore
// runs in its own goroutine (locked to an OS thread), next to the script engine.
package main

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	progressDelay   = 300 * time.Millisecond // show the window only when the work takes longer than this
	progressMaxIdle = 10000                  // max. milliseconds to wait for the Target to be ready for input
	progressTick    = 30                     // animation timer in milliseconds
)

var (
	gdi32                    = syscall.NewLazyDLL("gdi32.dll")
	gdiplus                  = syscall.NewLazyDLL("gdiplus.dll")
	procGetModuleHandleW     = kernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW     = user32.NewProc("RegisterClassExW")
	procCreateWindowExW      = user32.NewProc("CreateWindowExW")
	procDestroyWindow        = user32.NewProc("DestroyWindow")
	procDefWindowProcW       = user32.NewProc("DefWindowProcW")
	procShowWindow           = user32.NewProc("ShowWindow")
	procPostMessageW         = user32.NewProc("PostMessageW")
	procPostQuitMessage      = user32.NewProc("PostQuitMessage")
	procGetMessageW          = user32.NewProc("GetMessageW")
	procTranslateMessage     = user32.NewProc("TranslateMessage")
	procDispatchMessageW     = user32.NewProc("DispatchMessageW")
	procSetTimer             = user32.NewProc("SetTimer")
	procKillTimer            = user32.NewProc("KillTimer")
	procGetCursorPos         = user32.NewProc("GetCursorPos")
	procMonitorFromRect      = user32.NewProc("MonitorFromRect")
	procGetMonitorInfoW      = user32.NewProc("GetMonitorInfoW")
	procUpdateLayeredWindow  = user32.NewProc("UpdateLayeredWindow")
	procGetDC                = user32.NewProc("GetDC")
	procReleaseDC            = user32.NewProc("ReleaseDC")
	procGetIconInfo          = user32.NewProc("GetIconInfo")
	procDestroyIcon          = user32.NewProc("DestroyIcon")
	procPrivateExtractIconsW = user32.NewProc("PrivateExtractIconsW")
	procWaitForInputIdle     = user32.NewProc("WaitForInputIdle")
	procGetDpiForSystem      = user32.NewProc("GetDpiForSystem")
	procCreateCompatibleDC   = gdi32.NewProc("CreateCompatibleDC")
	procSelectObject         = gdi32.NewProc("SelectObject")
	procDeleteObject         = gdi32.NewProc("DeleteObject")
	procDeleteDC             = gdi32.NewProc("DeleteDC")
	procGetDIBits            = gdi32.NewProc("GetDIBits")

	procGdiplusStartup             = gdiplus.NewProc("GdiplusStartup")
	procGdiplusShutdown            = gdiplus.NewProc("GdiplusShutdown")
	procGdipCreateBitmapFromFile   = gdiplus.NewProc("GdipCreateBitmapFromFile")
	procGdipCreateBitmapFromScan0  = gdiplus.NewProc("GdipCreateBitmapFromScan0")
	procGdipGetImageWidth          = gdiplus.NewProc("GdipGetImageWidth")
	procGdipGetImageHeight         = gdiplus.NewProc("GdipGetImageHeight")
	procGdipGetImageGraphicsContext = gdiplus.NewProc("GdipGetImageGraphicsContext")
	procGdipSetSmoothingMode       = gdiplus.NewProc("GdipSetSmoothingMode")
	procGdipSetInterpolationMode   = gdiplus.NewProc("GdipSetInterpolationMode")
	procGdipSetPixelOffsetMode     = gdiplus.NewProc("GdipSetPixelOffsetMode")
	procGdipGraphicsClear          = gdiplus.NewProc("GdipGraphicsClear")
	procGdipDrawImageRectI         = gdiplus.NewProc("GdipDrawImageRectI")
	procGdipCreateSolidFill        = gdiplus.NewProc("GdipCreateSolidFill")
	procGdipFillRectangleI         = gdiplus.NewProc("GdipFillRectangleI")
	procGdipDeleteBrush            = gdiplus.NewProc("GdipDeleteBrush")
	procGdipCreateHBITMAPFromBitmap = gdiplus.NewProc("GdipCreateHBITMAPFromBitmap")
	procGdipDeleteGraphics         = gdiplus.NewProc("GdipDeleteGraphics")
	procGdipDisposeImage           = gdiplus.NewProc("GdipDisposeImage")
)

const (
	wsPopup          = 0x80000000
	wsExLayered      = 0x00080000
	wsExTopmost      = 0x00000008
	wsExToolWindow   = 0x00000080
	wsExNoActivate   = 0x08000000
	wsExTransparent  = 0x00000020
	swShowNoActivate = 4
	wmDestroy        = 0x0002
	wmClose          = 0x0010
	wmTimer          = 0x0113
	ulwAlpha         = 2
	acSrcAlpha       = 1
	pixelFormat32ARGB = 0x26200A

	colorBar   = 0xFF3399FF // blue running bar (same colour as the AutoHotkey version)
	colorTrack = 0x50808080 // semi-transparent grey track under the bar
)

type winPoint struct{ X, Y int32 }
type winSize struct{ CX, CY int32 }
type winRect struct{ Left, Top, Right, Bottom int32 }

type monitorInfo struct {
	CbSize    uint32
	RcMonitor winRect
	RcWork    winRect
	DwFlags   uint32
}

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type winMsg struct {
	Hwnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       winPoint
	LPrivate uint32
}

type blendFunction struct {
	BlendOp             byte
	BlendFlags          byte
	SourceConstantAlpha byte
	AlphaFormat         byte
}

type gdiplusStartupInput struct {
	GdiplusVersion           uint32
	DebugEventCallback       uintptr
	SuppressBackgroundThread int32
	SuppressExternalCodecs   int32
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

// progressWindow is one progress window session (PreLaunch or PostExit).
type progressWindow struct {
	mode     string
	iconFile string // PNG from the package, or "" for the icon of this exe

	mu      sync.Mutex
	hwnd    uintptr
	stopped bool
	done    chan struct{}
	cancel  chan struct{}

	// Only used on the window thread.
	icon         uintptr // GDI+ bitmap
	iconPixels   []byte  // pixel buffer of the exe icon (must stay alive while icon exists)
	iconW, iconH int32
	width        int32
	height       int32
	barY, barH   int32
	pos          winPoint
	phase        float64
	alpha        int
}

var (
	progressClassName, _ = syscall.UTF16PtrFromString("MSIXHelperProgress")
	progressClassOnce    sync.Once
	progressCurrent      *progressWindow // the window being serviced by the window thread
	progressWndProcPtr   = syscall.NewCallback(progressWndProc)
)

// progressMode reads Progress= from the INI section: Mouse (default), Center or None.
// An unknown value is logged as WARN and Mouse is used.
func progressMode(iniFile, section string) string {
	value := transForm(iniRead(iniFile, section, "Progress", ""))
	switch strings.ToLower(value) {
	case "none", "0", "off":
		return "None"
	case "center", "centre":
		return "Center"
	case "", "mouse":
		return "Mouse" // not set or empty: Mouse (default)
	default:
		log(logWarn, "Unknown Progress value '"+value+"' (use Mouse, Center or None). Mouse is used.")
		return "Mouse"
	}
}

// startProgress starts a progress window session. It returns nil when mode is None.
// Nothing is shown before progressDelay has passed.
func startProgress(mode string, info PackageInfo) *progressWindow {
	if mode == "None" {
		return nil
	}
	p := &progressWindow{mode: mode, done: make(chan struct{}), cancel: make(chan struct{})}
	if info.Packaged {
		p.iconFile = packageLogo(info.PackagePath, info.AppId)
	}
	go p.run()
	return p
}

// stop closes the window (when it is shown) and waits until the window thread has finished.
// Calling stop on a nil window or more than once is allowed.
func (p *progressWindow) stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		<-p.done
		return
	}
	p.stopped = true
	hwnd := p.hwnd
	close(p.cancel)
	p.mu.Unlock()
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
	<-p.done
}

// stopWhenReady closes the window as soon as the application is ready, and after progressMaxIdle at the latest.
// The started process may itself be a small launcher stub (LibreOffice soffice.exe/swriter.exe, Java launchers):
// such a stub starts or contacts the real program and never becomes "input idle" itself. So instead of only
// WaitForInputIdle on the started process, the window closes at the first of:
//   - the started process is ready for input (WaitForInputIdle),
//   - a NEW visible top-level window appears from any process of this package (the real application window),
//     or from a process outside the package that was started after the Target (0.15.4, e.g. Store Notepad),
//   - the started process has ended and no new window appeared within readyAfterExit (hand-off without a window).
func (p *progressWindow) stopWhenReady(hProcess syscall.Handle) {
	if p == nil {
		return
	}
	p.mu.Lock()
	running := !p.stopped
	p.mu.Unlock()
	if running {
		start := time.Now()
		reason := waitUntilReady(hProcess)
		log(logInfo, "Target ready after "+strconv.FormatInt(time.Since(start).Milliseconds(), 10)+" ms ("+reason+").")
	}
	p.stop()
}

const (
	readyPoll      = 100 * time.Millisecond  // how often the conditions are checked
	readyAfterExit = 2000 * time.Millisecond // extra wait for a window after the started process ended
	stillActive    = 259                     // STILL_ACTIVE exit code
	processQueryLimitedInformation = 0x1000
)

var (
	procEnumWindows                = user32.NewProc("EnumWindows")
	procIsWindowVisible            = user32.NewProc("IsWindowVisible")
	procGetWindow                  = user32.NewProc("GetWindow")
	procGetWindowThreadProcessId   = user32.NewProc("GetWindowThreadProcessId")
	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procGetPackageFamilyName       = kernel32.NewProc("GetPackageFamilyName")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")

	// state for the EnumWindows callback (one callback for the whole program: NewCallback slots are never freed)
	enumWindows  []uintptr
	enumCallback = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		enumWindows = append(enumWindows, hwnd)
		return 1
	})
)

// waitUntilReady implements the conditions of stopWhenReady and returns the reason for the log.
func waitUntilReady(hProcess syscall.Handle) string {
	family := os.Getenv("PackageFamilyName")
	before := map[uintptr]bool{}
	for _, h := range visibleTopWindows() {
		before[h] = true
	}
	inPackage := map[uint32]bool{} // cache: process id -> belongs to this package
	otherWindow := ""              // program of the first new window outside this package (for the log)
	newProcess := map[uint32]bool{} // cache: process id -> started after the Target (outside this package)
	startedAfter := time.Now().Add(-time.Second)
	self := uint32(os.Getpid())
	deadline := time.Now().Add(progressMaxIdle * time.Millisecond)
	var exitedAt time.Time

	for time.Now().Before(deadline) {
		switch r, _, _ := procWaitForInputIdle.Call(uintptr(hProcess), 0); uint32(r) {
		case 0:
			return "ready for input"
		case 0xFFFFFFFF: // WAIT_FAILED: console program or no message queue, nothing to wait for (as before)
			return "no input queue to wait for"
		}
		for _, h := range visibleTopWindows() {
			if before[h] {
				continue
			}
			var pid uint32
			procGetWindowThreadProcessId.Call(h, uintptr(unsafe.Pointer(&pid)))
			if pid == 0 || pid == self {
				continue
			}
			known, ok := inPackage[pid]
			if !ok {
				known = family != "" && processFamily(pid) == family
				inPackage[pid] = known
			}
			if known {
				return "application window shown"
			}
			// A window of a NEW process outside the package also counts: a stub such as notepad.exe on
			// Windows Server 2025 starts the Store version of the program, which has its own package.
			// Programs that were already running (Explorer, other applications) are ignored.
			isNew, ok := newProcess[pid]
			if !ok {
				isNew = processStartedAfter(pid, startedAfter)
				newProcess[pid] = isNew
			}
			if isNew {
				return "application window shown by " + processName(pid) + ", outside this package"
			}
			if otherWindow == "" {
				otherWindow = processName(pid)
			}
		}
		if exitedAt.IsZero() {
			var code uint32
			if syscall.GetExitCodeProcess(hProcess, &code) == nil && code != stillActive {
				exitedAt = time.Now()
			}
		} else if time.Since(exitedAt) >= readyAfterExit {
			return "started process ended"
		}
		time.Sleep(readyPoll)
	}
	reason := "not ready within " + strconv.Itoa(progressMaxIdle/1000) + " seconds"
	if exitedAt.IsZero() {
		reason += "; the started process is still running and never reported ready for input"
	}
	if otherWindow != "" {
		reason += "; a new window appeared from " + otherWindow + ", which was already running outside this package"
	} else {
		reason += "; no new window appeared"
	}
	return reason
}

// processStartedAfter reports whether the process was created after t.
func processStartedAfter(pid uint32, t time.Time) bool {
	h, _, _ := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return false
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	var created, exited, kernelTime, userTime syscall.Filetime
	if err := syscall.GetProcessTimes(syscall.Handle(h), &created, &exited, &kernelTime, &userTime); err != nil {
		return false
	}
	return time.Unix(0, created.Nanoseconds()).After(t)
}

// processName returns the file name of a process, or "process <id>".
func processName(pid uint32) string {
	name := "process " + strconv.FormatUint(uint64(pid), 10)
	h, _, _ := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return name
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if r, _, _ := procQueryFullProcessImageNameW.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return name
	}
	full := syscall.UTF16ToString(buf[:n])
	return full[strings.LastIndex(full, `\`)+1:]
}

// visibleTopWindows returns the visible top-level windows without an owner.
func visibleTopWindows() []uintptr {
	enumWindows = enumWindows[:0]
	procEnumWindows.Call(enumCallback, 0)
	var list []uintptr
	for _, h := range enumWindows {
		if v, _, _ := procIsWindowVisible.Call(h); v == 0 {
			continue
		}
		if owner, _, _ := procGetWindow.Call(h, 4); owner != 0 { // GW_OWNER: skip dialogs/tool windows of other windows
			continue
		}
		list = append(list, h)
	}
	return list
}

// processFamily returns the package family name of a process, or "" when it has none (or no access).
func processFamily(pid uint32) string {
	h, _, _ := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	buf := make([]uint16, 256)
	n := uint32(len(buf))
	if r, _, _ := procGetPackageFamilyName.Call(h, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&buf[0]))); r != 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// run is the window thread: wait for progressDelay, create the window and run the message loop.
func (p *progressWindow) run() {
	defer close(p.done)
	select {
	case <-p.cancel:
		return // the work was done before the delay: show nothing
	case <-time.After(progressDelay):
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var token uintptr
	input := gdiplusStartupInput{GdiplusVersion: 1}
	if r, _, _ := procGdiplusStartup.Call(uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&input)), 0); r != 0 {
		log(logWarn, "Progress window not available: GDI+ could not be started.")
		return
	}
	defer procGdiplusShutdown.Call(token)

	if !p.loadIcon() {
		log(logWarn, "Progress window not available: no icon found.")
		return
	}
	defer p.freeIcon()
	p.layout()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	progressClassOnce.Do(func() {
		wc := wndClassEx{LpfnWndProc: progressWndProcPtr, HInstance: hInstance, LpszClassName: progressClassName}
		wc.CbSize = uint32(unsafe.Sizeof(wc))
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})

	progressCurrent = p
	hwnd, _, err := procCreateWindowExW.Call(wsExLayered|wsExTopmost|wsExToolWindow|wsExNoActivate|wsExTransparent,
		uintptr(unsafe.Pointer(progressClassName)), 0, wsPopup,
		uintptr(p.pos.X), uintptr(p.pos.Y), uintptr(p.width), uintptr(p.height), 0, 0, hInstance, 0)
	if hwnd == 0 {
		log(logWarn, "Progress window could not be created: "+err.Error())
		return
	}

	p.mu.Lock()
	if p.stopped { // stop() was called while the window was being created
		p.mu.Unlock()
		procDestroyWindow.Call(hwnd)
		return
	}
	p.hwnd = hwnd
	p.mu.Unlock()

	p.render()
	procShowWindow.Call(hwnd, swShowNoActivate)
	procSetTimer.Call(hwnd, 1, progressTick, 0)

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 { // 0 = WM_QUIT, -1 = error
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func progressWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmTimer:
		if p := progressCurrent; p != nil {
			p.phase += float64(progressTick) / 1200 // one sweep every 1.2 seconds
			if p.phase > 1 {
				p.phase -= 1
			}
			p.render()
		}
		return 0
	case wmClose:
		procKillTimer.Call(hwnd, 1)
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// layout calculates the size (DPI aware) and the position of the window.
func (p *progressWindow) layout() {
	dpi := int32(96)
	if procGetDpiForSystem.Find() == nil {
		if d, _, _ := procGetDpiForSystem.Call(); d != 0 {
			dpi = int32(d)
		}
	}
	scale := func(v int32) int32 { return v * dpi / 96 }

	// Icon 50 pixels wide (same as the AutoHotkey version), height keeps the aspect ratio.
	w := scale(50)
	h := w
	if p.iconW > 0 && p.iconH > 0 {
		h = w * p.iconH / p.iconW
	}
	p.iconW, p.iconH = w, h
	p.barH = scale(5)
	p.barY = h + scale(4)
	p.width, p.height = w, p.barY+p.barH

	var cursor winPoint
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&cursor)))
	r := winRect{cursor.X, cursor.Y, cursor.X + 1, cursor.Y + 1}
	mon, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&r)), 2) // MONITOR_DEFAULTTONEAREST
	mi := monitorInfo{}
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	work := winRect{0, 0, 1024, 768}
	if ok, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi))); ok != 0 {
		work = mi.RcWork
	}

	if p.mode == "Center" {
		p.pos = winPoint{(work.Left + work.Right - p.width) / 2, (work.Top + work.Bottom - p.height) / 2}
		return
	}
	// Mouse: a little to the right of and below the pointer; flip to the other side near the edge of the screen.
	gap := scale(16)
	x, y := cursor.X+gap, cursor.Y+gap
	if x+p.width > work.Right {
		x = cursor.X - gap - p.width
	}
	if y+p.height > work.Bottom {
		y = cursor.Y - gap - p.height
	}
	p.pos = winPoint{clamp(x, work.Left, work.Right-p.width), clamp(y, work.Top, work.Bottom-p.height)}
}

func clamp(v, lo, hi int32) int32 {
	if v > hi {
		v = hi
	}
	if v < lo {
		v = lo
	}
	return v
}

// render draws icon and running bar into a 32-bit bitmap and shows it with per-pixel alpha.
func (p *progressWindow) render() {
	var bmp, g uintptr
	if r, _, _ := procGdipCreateBitmapFromScan0.Call(uintptr(p.width), uintptr(p.height), 0, pixelFormat32ARGB, 0,
		uintptr(unsafe.Pointer(&bmp))); r != 0 {
		return
	}
	defer procGdipDisposeImage.Call(bmp)
	if r, _, _ := procGdipGetImageGraphicsContext.Call(bmp, uintptr(unsafe.Pointer(&g))); r != 0 {
		return
	}
	procGdipSetSmoothingMode.Call(g, 4)     // anti-alias
	procGdipSetInterpolationMode.Call(g, 7) // high quality bicubic
	procGdipSetPixelOffsetMode.Call(g, 4)   // high quality
	procGdipGraphicsClear.Call(g, 0)        // fully transparent
	procGdipDrawImageRectI.Call(g, p.icon, 0, 0, uintptr(p.iconW), uintptr(p.iconH))

	fill := func(color uint32, x, y, w, h int32) {
		var brush uintptr
		if r, _, _ := procGdipCreateSolidFill.Call(uintptr(color), uintptr(unsafe.Pointer(&brush))); r == 0 {
			procGdipFillRectangleI.Call(g, brush, uintptr(x), uintptr(y), uintptr(w), uintptr(h))
			procGdipDeleteBrush.Call(brush)
		}
	}
	fill(colorTrack, 0, p.barY, p.width, p.barH)
	segment := p.width * 35 / 100
	x := int32(float64(p.width+segment)*p.phase) - segment
	if x < 0 {
		fill(colorBar, 0, p.barY, segment+x, p.barH)
	} else {
		fill(colorBar, x, p.barY, min32(segment, p.width-x), p.barH)
	}
	procGdipDeleteGraphics.Call(g)

	var hbm uintptr
	if r, _, _ := procGdipCreateHBITMAPFromBitmap.Call(bmp, uintptr(unsafe.Pointer(&hbm)), 0); r != 0 {
		return
	}
	defer procDeleteObject.Call(hbm)
	hdc, _, _ := procCreateCompatibleDC.Call(0)
	defer procDeleteDC.Call(hdc)
	old, _, _ := procSelectObject.Call(hdc, hbm)
	defer procSelectObject.Call(hdc, old)

	// Fade in during the first frames.
	if p.alpha < 255 {
		p.alpha += 40
		if p.alpha > 255 {
			p.alpha = 255
		}
	}
	size := winSize{p.width, p.height}
	src := winPoint{}
	blend := blendFunction{SourceConstantAlpha: byte(p.alpha), AlphaFormat: acSrcAlpha}
	procUpdateLayeredWindow.Call(p.hwnd, 0, uintptr(unsafe.Pointer(&p.pos)), uintptr(unsafe.Pointer(&size)),
		hdc, uintptr(unsafe.Pointer(&src)), 0, uintptr(unsafe.Pointer(&blend)), ulwAlpha)
}

func min32(a, b int32) int32 {
	if a < b {
		return a
	}
	return b
}

// ------------------------------------------------------------------ Icon ------------------------------------------------------------------

// loadIcon loads the PNG logo from the package, otherwise the icon of this exe.
func (p *progressWindow) loadIcon() bool {
	if p.iconFile != "" {
		name, _ := syscall.UTF16PtrFromString(p.iconFile)
		if r, _, _ := procGdipCreateBitmapFromFile.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&p.icon))); r == 0 {
			var w, h uint32
			procGdipGetImageWidth.Call(p.icon, uintptr(unsafe.Pointer(&w)))
			procGdipGetImageHeight.Call(p.icon, uintptr(unsafe.Pointer(&h)))
			p.iconW, p.iconH = int32(w), int32(h)
			return true
		}
		p.icon = 0
		log(logWarn, "Progress window could not load '"+p.iconFile+"'. The icon of the helper is used.")
	}
	return p.loadExeIcon()
}

// loadExeIcon extracts a 256x256 icon from this exe and converts it to a GDI+ bitmap with alpha channel.
func (p *progressWindow) loadExeIcon() bool {
	exe, _ := os.Executable()
	name, _ := syscall.UTF16PtrFromString(exe)
	const size = 256
	var hicon uintptr
	n, _, _ := procPrivateExtractIconsW.Call(uintptr(unsafe.Pointer(name)), 0, size, size, uintptr(unsafe.Pointer(&hicon)), 0, 1, 0)
	if n == 0 || n == 0xFFFFFFFF || hicon == 0 {
		return false
	}
	defer procDestroyIcon.Call(hicon)

	var ii iconInfo
	if r, _, _ := procGetIconInfo.Call(hicon, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return false
	}
	defer procDeleteObject.Call(ii.HbmMask)
	if ii.HbmColor == 0 {
		return false
	}
	defer procDeleteObject.Call(ii.HbmColor)

	// Read the colour bitmap as 32-bit top-down BGRA (the pixel layout GDI+ uses for 32bppARGB).
	var bi struct {
		Header bitmapInfoHeader
		Colors [4]uint32
	}
	bi.Header = bitmapInfoHeader{BiSize: uint32(unsafe.Sizeof(bitmapInfoHeader{})), BiWidth: size, BiHeight: -size, BiPlanes: 1, BiBitCount: 32}
	pixels := make([]byte, size*size*4)
	hdc, _, _ := procGetDC.Call(0)
	lines, _, _ := procGetDIBits.Call(hdc, ii.HbmColor, 0, size, uintptr(unsafe.Pointer(&pixels[0])), uintptr(unsafe.Pointer(&bi)), 0)
	procReleaseDC.Call(0, hdc)
	if lines == 0 {
		return false
	}
	// Old icons without alpha channel: make them opaque.
	hasAlpha := false
	for i := 3; i < len(pixels); i += 4 {
		if pixels[i] != 0 {
			hasAlpha = true
			break
		}
	}
	if !hasAlpha {
		for i := 3; i < len(pixels); i += 4 {
			pixels[i] = 0xFF
		}
	}
	if r, _, _ := procGdipCreateBitmapFromScan0.Call(size, size, size*4, pixelFormat32ARGB,
		uintptr(unsafe.Pointer(&pixels[0])), uintptr(unsafe.Pointer(&p.icon))); r != 0 {
		p.icon = 0
		return false
	}
	p.iconPixels = pixels // GDI+ uses this buffer directly: keep it alive
	p.iconW, p.iconH = size, size
	return true
}

func (p *progressWindow) freeIcon() {
	if p.icon != 0 {
		procGdipDisposeImage.Call(p.icon)
		p.icon = 0
	}
	p.iconPixels = nil
}

// packageLogo finds the Square44x44Logo of the application in AppxManifest.xml and returns the largest
// matching PNG in the package (e.g. ...scale-400.png). Returns "" when nothing is found.
func packageLogo(packagePath, appId string) string {
	// Same file name as the AutoHotkey version first (MSIX Packaging Tool naming).
	if f := packagePath + `\Assets\` + appId + "-Square44x44Logo.scale-400.png"; fileExists(f) {
		return f
	}
	data, err := os.ReadFile(packagePath + `\AppxManifest.xml`)
	if err != nil {
		return ""
	}
	manifest := string(data)
	lower := strings.ToLower(manifest)

	// Search inside <Application Id="<appId>" ...> ... </Application>; otherwise the first logo in the manifest.
	start, end := 0, len(lower)
	for i := 0; ; {
		j := strings.Index(lower[i:], "<application ")
		if j < 0 {
			break
		}
		j += i
		tagEnd := strings.IndexByte(lower[j:], '>')
		if tagEnd < 0 {
			break
		}
		if strings.EqualFold(attributeValue(manifest[j:j+tagEnd], "Id"), appId) {
			start = j
			if k := strings.Index(lower[j:], "</application>"); k >= 0 {
				end = j + k
			}
			break
		}
		i = j + tagEnd
	}
	logo := attributeValue(manifest[start:end], "Square44x44Logo")
	if logo == "" {
		return ""
	}
	return largestVariant(packagePath + `\` + strings.ReplaceAll(logo, "/", `\`))
}

// attributeValue returns the value of name="value" (case-insensitive name) in s, or "".
func attributeValue(s, name string) string {
	lower := strings.ToLower(s)
	key := strings.ToLower(name) + `="`
	for i := 0; ; {
		j := strings.Index(lower[i:], key)
		if j < 0 {
			return ""
		}
		j += i
		// The attribute name must start after a space or ':' (e.g. uap:VisualElements Square44x44Logo=).
		if j == 0 || lower[j-1] == ' ' || lower[j-1] == '\t' || lower[j-1] == '\n' || lower[j-1] == '\r' {
			v := s[j+len(key):]
			if k := strings.IndexByte(v, '"'); k >= 0 {
				return v[:k]
			}
			return ""
		}
		i = j + len(key)
	}
}

// largestVariant: Assets\Logo.png is stored as Logo.scale-100.png, Logo.scale-400.png, Logo.targetsize-48.png, ...
// The largest file is the one with the highest resolution.
func largestVariant(logo string) string {
	dir := parentDir(logo)
	base := logo[len(dir)+1:]
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	best, bestSize := "", uint32(0)
	if fileExists(logo) {
		best = logo
	}
	pattern, _ := syscall.UTF16PtrFromString(dir + `\` + base + "*.png")
	var data syscall.Win32finddata
	h, err := syscall.FindFirstFile(pattern, &data)
	if err != nil {
		return best
	}
	defer syscall.FindClose(h)
	for {
		if data.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY == 0 && data.FileSizeLow > bestSize {
			best, bestSize = dir+`\`+syscall.UTF16ToString(data.FileName[:]), data.FileSizeLow
		}
		if syscall.FindNextFile(h, &data) != nil {
			break
		}
	}
	return best
}
