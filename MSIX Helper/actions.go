//go:build windows

// actions.go - Run, FileAppend, StringReplace, FileCreateShortcut and Download for the PreLaunch and PostExit scripts.
//
//	Run,<command line>[,<working dir>][,<Min|Max|Hide>][,<NoWait 1/0>][,<PSF 1/0>]
//	FileAppend,<text>,<file>[,<encoding>]
//	StringReplace,<source>,<find>,<replace with>[,<destination>][,<overwrite 1/0>][,<case sensitive 1/0>]
//	FileCreateShortcut,<target>,<link file>[,<working dir>][,<args>][,<description>][,<icon file>][,<shortcut key>][,<icon number>][,<run state>]
//	Download,<url>,<file>
package main

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

var (
	procShellExecuteExW      = shell32.NewProc("ShellExecuteExW")
	procGetProcessId         = kernel32.NewProc("GetProcessId")
	procWideCharToMultiByte  = kernel32.NewProc("WideCharToMultiByte")
	procCoInitializeEx       = ole32.NewProc("CoInitializeEx")
	procCoUninitialize       = ole32.NewProc("CoUninitialize")
	procCoCreateInstance     = ole32.NewProc("CoCreateInstance")
	urlmon                   = syscall.NewLazyDLL("urlmon.dll")
	procURLDownloadToFileW   = urlmon.NewProc("URLDownloadToFileW")
	wininet                  = syscall.NewLazyDLL("wininet.dll")
	procDeleteUrlCacheEntryW = wininet.NewProc("DeleteUrlCacheEntryW")
)

// ------------------------------------------------------------------ Run ------------------------------------------------------------------

// runAction: Run,<command line>[,<working dir>][,<Min|Max|Hide>][,<NoWait>][,<PSF>]
// NoWait empty or 0 = wait for the process to stop (same as the AutoHotkey version).
// PSF=1 injects PsfRuntime into the process (Go version only).
// Documents and URLs are opened with their associated application (like AutoHotkey Run).
// A relative program, file or working dir is relative to the folder of this exe (see paths.go).
func runAction(f []string) {
	target := commandPath(transForm(field(f, 1)))
	workingDir := localPath(transForm(field(f, 2)))
	options := transForm(field(f, 3))
	noWait := transForm(field(f, 4))
	wait := noWait == "" || noWait == "0"

	psfDll := ""
	if transForm(field(f, 5)) == "1" {
		psfDll = scriptPsfRuntime()
	}
	if wait {
		log(logInfo, "Run and wait for Target: "+target)
	} else {
		log(logInfo, "Run Target: "+target)
	}
	log(logInfo, "Working directory: "+workingDir)
	if options != "" {
		log(logInfo, "Options: "+options)
	}
	if target == "" {
		log(logWarn, "Run failed: no Target specified.")
		return
	}

	var pid, exitCode uint32
	var err error
	hasProcess := true
	if isURL(target) {
		// A link is opened with its associated application right away (CreateProcess can not start it).
		if psfDll != "" {
			log(logWarn, "PSF=1 is ignored because the Run target is a link.")
		}
		pid, exitCode, hasProcess, err = shellExecute(target, workingDir, options, wait)
	} else {
		pid, exitCode, err = startProcess(target, workingDir, options, psfDll, wait, nil)
	}
	if err != nil && !isURL(target) && psfDll == "" && shellCandidate(err) {
		// Not an executable: open it like Explorer does (document, folder, URL).
		pid, exitCode, hasProcess, err = shellExecute(target, workingDir, options, wait)
	}
	switch {
	case err != nil:
		log(logWarn, "Run failed with Error: "+err.Error())
	case !hasProcess:
		log(logInfo, "Run target successfully opened with its associated application (no process to wait for).")
	case wait:
		log(logInfo, "Run target with Process Id '"+utoa(pid)+"' successfully stopped with return code: "+utoa(exitCode))
	default:
		log(logInfo, "Run target with Process Id '"+utoa(pid)+"' successfully started.")
	}
}

// shellCandidate: CreateProcess errors that mean "this is not something CreateProcess can start".
func shellCandidate(err error) bool {
	switch err {
	case syscall.Errno(2), syscall.Errno(3), syscall.Errno(5), syscall.Errno(123), syscall.Errno(193):
		return true
	}
	return false
}

// scriptPsfRuntime returns the PsfRuntime dll for a Run action with PSF=1, or "" when it cannot be used.
func scriptPsfRuntime() string {
	packagePath := os.Getenv("PackagePath")
	if packagePath == "" {
		log(logWarn, "PSF=1 is ignored because this process is not running inside an MSIX package.")
		return ""
	}
	dll := packagePath + `\PsfRuntime` + bitness() + ".dll"
	switch {
	case !fileExists(dll):
		log(logWarn, "PSF runtime not found: "+dll+". Run starts without PSF.")
	case !fileExists(packagePath + `\config.json`):
		log(logWarn, "PSF configuration file not found: "+packagePath+`\config.json. Run starts without PSF.`)
	default:
		log(logInfo, "PSF enabled for Run: "+dll)
		return dll
	}
	return ""
}

type shellExecuteInfo struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	hIcon        uintptr
	hProcess     syscall.Handle
}

// shellExecute opens a command line ("<file>" <parameters>) with its associated application.
func shellExecute(target, workingDir, options string, wait bool) (pid, exitCode uint32, hasProcess bool, err error) {
	file, params := splitCommand(target)
	return shellExecuteFile(file, params, workingDir, options, wait, nil)
}

// shellExecuteFile opens a file, folder or link with its associated application (like Explorer does).
// hasProcess is false when Windows gives no process back (for example a link opened in a browser that
// is already running): then there is nothing to wait for.
// started (optional) is called with the process handle right after the process is running.
func shellExecuteFile(file, params, workingDir, options string, wait bool, started func(syscall.Handle)) (pid, exitCode uint32, hasProcess bool, err error) {
	// Microsoft advises COM initialization before ShellExecuteEx (protocol handlers and shell extensions use COM).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procCoInitializeEx.Call(0, 2|4); !failed(hr) { // COINIT_APARTMENTTHREADED | COINIT_DISABLE_OLE1DDE
		defer procCoUninitialize.Call()
	}
	sei := shellExecuteInfo{fMask: 0x40 | 0x400, nShow: 1} // SEE_MASK_NOCLOSEPROCESS | SEE_MASK_FLAG_NO_UI, SW_SHOWNORMAL
	sei.cbSize = uint32(unsafe.Sizeof(sei))
	for _, opt := range strings.Fields(strings.ToLower(options)) {
		switch opt {
		case "hide":
			sei.nShow = 0
		case "min":
			sei.nShow = 7
		case "max":
			sei.nShow = 3
		}
	}
	sei.lpFile, _ = syscall.UTF16PtrFromString(file)
	if params != "" {
		sei.lpParameters, _ = syscall.UTF16PtrFromString(params)
	}
	if workingDir != "" {
		sei.lpDirectory, _ = syscall.UTF16PtrFromString(workingDir)
	}
	r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r == 0 {
		return 0, 0, false, callErr
	}
	if sei.hProcess == 0 {
		return 0, 0, false, nil
	}
	defer syscall.CloseHandle(sei.hProcess)
	p, _, _ := procGetProcessId.Call(uintptr(sei.hProcess))
	if started != nil {
		started(sei.hProcess)
	}
	if !wait {
		return uint32(p), 0, true, nil
	}
	if _, err = syscall.WaitForSingleObject(sei.hProcess, syscall.INFINITE); err != nil {
		return uint32(p), 0, true, err
	}
	err = syscall.GetExitCodeProcess(sei.hProcess, &exitCode)
	return uint32(p), exitCode, true, err
}

// ------------------------------------------------------------------ Text encodings ------------------------------------------------------------------

// textEncoding describes how a text file is stored. codePage 1200 = UTF-16 LE, 65001 = UTF-8, 0 = ANSI (system code page).
type textEncoding struct {
	name     string
	codePage uint32
	bom      bool
}

var (
	encUTF8    = textEncoding{"UTF-8", 65001, true}
	encUTF8Raw = textEncoding{"UTF-8-RAW", 65001, false}
	encUTF16   = textEncoding{"UTF-16", 1200, true}
	encANSI    = textEncoding{"CP0", 0, false}
)

// parseEncoding accepts the AutoHotkey names: UTF-8, UTF-8-RAW, UTF-16, UTF-16-RAW, CP0 (ANSI), CPnnn or a number.
func parseEncoding(s string) (textEncoding, bool) {
	u := strings.ToUpper(strings.TrimSpace(s))
	switch u {
	case "UTF-8", "UTF8":
		return encUTF8, true
	case "UTF-8-RAW", "UTF8-RAW":
		return encUTF8Raw, true
	case "UTF-16", "UTF16":
		return encUTF16, true
	case "UTF-16-RAW", "UTF16-RAW":
		return textEncoding{"UTF-16-RAW", 1200, false}, true
	case "CP0", "ANSI":
		return encANSI, true
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(u, "CP"), 10, 32)
	if err != nil {
		return textEncoding{}, false
	}
	switch n {
	case 65001:
		return encUTF8Raw, true
	case 1200:
		return textEncoding{"UTF-16-RAW", 1200, false}, true
	}
	return textEncoding{"CP" + strconv.FormatUint(n, 10), uint32(n), false}, true
}

// decodeText detects the encoding of a file (BOM, valid UTF-8, otherwise ANSI) and returns the text unchanged
// (line endings are kept).
func decodeText(data []byte) (string, textEncoding) {
	switch {
	case len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE:
		u := make([]uint16, (len(data)-2)/2)
		for i := range u {
			u[i] = uint16(data[2+2*i]) | uint16(data[3+2*i])<<8
		}
		return string(utf16.Decode(u)), encUTF16
	case len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF:
		return string(data[3:]), encUTF8
	case utf8.Valid(data):
		return string(data), encUTF8Raw
	default:
		return codePageToString(data, 0), encANSI
	}
}

// encodeText converts text to bytes in the given encoding, with a BOM when withBOM is true and the encoding has one.
func encodeText(s string, enc textEncoding, withBOM bool) []byte {
	var out []byte
	switch enc.codePage {
	case 1200:
		if withBOM && enc.bom {
			out = append(out, 0xFF, 0xFE)
		}
		for _, c := range utf16.Encode([]rune(s)) {
			out = append(out, byte(c), byte(c>>8))
		}
	case 65001:
		if withBOM && enc.bom {
			out = append(out, 0xEF, 0xBB, 0xBF)
		}
		out = append(out, s...)
	default:
		out = stringToCodePage(s, enc.codePage)
	}
	return out
}

func codePageToString(data []byte, codePage uint32) string {
	if len(data) == 0 {
		return ""
	}
	n, _, _ := procMultiByteToWideChar.Call(uintptr(codePage), 0, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 0, 0)
	if n == 0 {
		return string(data)
	}
	buf := make([]uint16, n)
	procMultiByteToWideChar.Call(uintptr(codePage), 0, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&buf[0])), n)
	return string(utf16.Decode(buf))
}

func stringToCodePage(s string, codePage uint32) []byte {
	u := utf16.Encode([]rune(s))
	if len(u) == 0 {
		return nil
	}
	n, _, _ := procWideCharToMultiByte.Call(uintptr(codePage), 0, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)), 0, 0, 0, 0)
	if n == 0 {
		return []byte(s)
	}
	buf := make([]byte, n)
	procWideCharToMultiByte.Call(uintptr(codePage), 0, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)), uintptr(unsafe.Pointer(&buf[0])), n, 0, 0)
	return buf
}

// ------------------------------------------------------------------ FileAppend ------------------------------------------------------------------

// fileAppendAction: FileAppend,<text>,<file>[,<encoding>]. A line ending (CR+LF) is added after the text.
// Without an encoding an existing file keeps its own encoding and a new file is created as UTF-8 (with BOM).
func fileAppendAction(f []string) {
	text := transForm(field(f, 1))
	file := localPath(transForm(field(f, 2)))
	encName := transForm(field(f, 3))

	existing, readErr := os.ReadFile(file)
	isNew := readErr != nil || len(existing) == 0
	enc := encUTF8
	if encName != "" {
		var ok bool
		if enc, ok = parseEncoding(encName); !ok {
			log(logInfo, "FileAppend write text '"+text+"' to file: "+file+" ("+encName+")")
			log(logWarn, "FileAppend failed: unknown encoding '"+encName+"' (use UTF-8, UTF-8-RAW, UTF-16, UTF-16-RAW, CP0 or CPnnn).")
			return
		}
	} else if !isNew {
		_, enc = decodeText(existing)
	}
	log(logInfo, "FileAppend write text '"+text+"' to file: "+file+" ("+enc.name+")")

	h, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log(logWarn, "FileAppend failed with Error: "+err.Error())
		return
	}
	_, err = h.Write(encodeText(text+"\r\n", enc, isNew))
	if cerr := h.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		log(logWarn, "FileAppend failed with Error: "+err.Error())
		return
	}
	log(logInfo, "FileAppend successfully executed.")
}

// ------------------------------------------------------------------ StringReplace ------------------------------------------------------------------

// stringReplaceAction: StringReplace,<source>,<find>,<replace with>[,<destination>][,<overwrite>][,<case sensitive>]
// Without a destination (or destination = source) the source file is changed. The encoding of the source file is kept.
// Like AutoHotkey StrReplace the search is not case sensitive, unless the 6th parameter is 1.
func stringReplaceAction(f []string) {
	source := localPath(transForm(field(f, 1)))
	find := transForm(field(f, 2))
	replace := transForm(field(f, 3))
	dest := localPath(transForm(field(f, 4)))
	overwrite := transForm(field(f, 5)) == "1"
	caseSense := transForm(field(f, 6)) == "1"
	if dest == "" {
		dest = source
	}
	inPlace := strings.EqualFold(dest, source)
	log(logInfo, "StringReplace text '"+find+"' with '"+replace+"' using source file '"+source+"' for destination file: '"+dest+"' (OverWrite="+boolToStr(overwrite)+")")

	data, err := os.ReadFile(source)
	switch {
	case err != nil && os.IsNotExist(err):
		log(logWarn, "'"+source+"' not found. Nothing to replace.")
		return
	case err != nil:
		log(logWarn, "StringReplace failed with Error: "+err.Error())
		return
	case find == "":
		log(logWarn, "StringReplace failed: no text to find specified.")
		return
	case !inPlace && !overwrite && pathExists(dest):
		log(logInfo, "'"+dest+"' already exists.")
		return
	}

	text, enc := decodeText(data)
	var count int
	if caseSense {
		count = strings.Count(text, find)
		text = strings.ReplaceAll(text, find, replace)
	} else {
		text, count = replaceFold(text, find, replace)
	}
	if inPlace && count == 0 {
		log(logInfo, "Text '"+find+"' not found. The file is not changed.")
		return
	}
	if err := os.WriteFile(dest, encodeText(text, enc, true), 0o644); err != nil {
		log(logWarn, "StringReplace failed with Error: "+err.Error())
		return
	}
	log(logInfo, "StringReplace successfully executed ("+strconv.Itoa(count)+" replacement(s), "+enc.name+").")
}

// replaceFold replaces every case-insensitive occurrence of old by new and returns the number of replacements.
func replaceFold(s, old, new string) (string, int) {
	oldRunes := utf8.RuneCountInString(old)
	var b strings.Builder
	count := 0
	for i := 0; i < len(s); {
		j, k := i, 0
		for k < oldRunes && j < len(s) {
			_, size := utf8.DecodeRuneInString(s[j:])
			j += size
			k++
		}
		if k == oldRunes && strings.EqualFold(s[i:j], old) {
			b.WriteString(new)
			count++
			i = j
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String(), count
}

// ------------------------------------------------------------------ FileCreateShortcut ------------------------------------------------------------------

var (
	clsidShellLink  = GUID{0x00021401, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidIShellLinkW  = GUID{0x000214F9, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidIPersistFile = GUID{0x0000010B, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

// Method numbers in the COM vtables (IUnknown = 0..2).
const (
	vtRelease             = 2
	vtQueryInterface      = 0
	slSetDescription      = 7
	slSetWorkingDirectory = 9
	slSetArguments        = 11
	slSetHotkey           = 13
	slSetShowCmd          = 15
	slSetIconLocation     = 17
	slSetPath             = 20
	pfSave                = 6
)

// fileCreateShortcutAction: same parameters as AutoHotkey FileCreateShortcut.
// Shortcut key: a letter, digit or F1..F24; Ctrl+Alt is added automatically (same as AutoHotkey).
// Run state: 1 = normal, 3 = maximized, 7 = minimized.
func fileCreateShortcutAction(f []string) {
	target := programPath(transForm(field(f, 1)))
	link := localPath(transForm(field(f, 2)))
	dir := localPath(transForm(field(f, 3)))
	args := transForm(field(f, 4))
	desc := transForm(field(f, 5))
	icon := programPath(transForm(field(f, 6)))
	key := strings.TrimSpace(field(f, 7))
	iconNumber := strings.TrimSpace(field(f, 8))
	runState := strings.TrimSpace(field(f, 9))
	if iconNumber == "" {
		iconNumber = "1"
	}
	if runState == "" {
		runState = "1"
	}
	log(logInfo, "FileCreateShortcut using the following properties: Target = '"+target+"' LinkFile = '"+link+"' WorkingDir = '"+dir+
		"' Args = '"+args+"' Description = '"+desc+"' IconFile = '"+icon+"' ShortcutKey = '"+key+"' IconNumber = '"+iconNumber+"' RunState = '"+runState+"'")

	if target == "" || link == "" {
		log(logWarn, "FileCreateShortcut failed: Target and LinkFile are required.")
		return
	}
	if !strings.HasSuffix(strings.ToLower(link), ".lnk") {
		link += ".lnk"
	}
	hotkey, ok := shortcutHotkey(key)
	if !ok {
		log(logWarn, "Shortcut key '"+key+"' is not supported (use a letter, digit or F1..F24) and is ignored.")
	}
	iconIndex, err := strconv.Atoi(iconNumber)
	if err != nil || iconIndex < 1 {
		iconIndex = 1
	}
	show, err := strconv.Atoi(runState)
	if err != nil || (show != 1 && show != 3 && show != 7) {
		show = 1
	}

	if err := createShortcut(target, link, dir, args, desc, icon, hotkey, iconIndex-1, show); err != nil {
		log(logWarn, "FileCreateShortcut failed with Error: "+err.Error())
		return
	}
	log(logInfo, "FileCreateShortcut successfully executed.")
}

func shortcutHotkey(key string) (uint16, bool) {
	k := strings.ToUpper(key)
	var vk uint16
	switch {
	case k == "":
		return 0, true
	case len(k) == 1 && (k[0] >= 'A' && k[0] <= 'Z' || k[0] >= '0' && k[0] <= '9'):
		vk = uint16(k[0])
	case len(k) >= 2 && k[0] == 'F':
		n, err := strconv.Atoi(k[1:])
		if err != nil || n < 1 || n > 24 {
			return 0, false
		}
		vk = uint16(0x70 + n - 1)
	default:
		return 0, false
	}
	return vk | (0x02|0x04)<<8, true // HOTKEYF_CONTROL | HOTKEYF_ALT
}

// comCall calls method number index of a COM object (the object pointer is the first parameter).
func comCall(obj uintptr, index int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return r
}

func failed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

// hrError turns an HRESULT into an error with the Windows message when it wraps a Win32 error code.
func hrError(hr uintptr) error {
	h := uint32(hr)
	msg := "0x" + strings.ToUpper(strconv.FormatUint(uint64(h), 16))
	if h>>16 == 0x8007 {
		msg += " " + syscall.Errno(h&0xFFFF).Error()
	}
	return textError(msg)
}

func createShortcut(target, link, dir, args, desc, icon string, hotkey uint16, iconIndex, show int) error {
	// COM objects belong to the thread that created them: keep this goroutine on one OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := procCoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED
	if hr == 0 || hr == 1 {                   // S_OK or S_FALSE (already initialized)
		defer procCoUninitialize.Call()
	}

	var shellLink uintptr
	hr, _, _ = procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellLink)), 0, 1, // CLSCTX_INPROC_SERVER
		uintptr(unsafe.Pointer(&iidIShellLinkW)), uintptr(unsafe.Pointer(&shellLink)))
	if failed(hr) {
		return hrError(hr)
	}
	defer comCall(shellLink, vtRelease)

	pTarget, _ := syscall.UTF16PtrFromString(target)
	pDir, _ := syscall.UTF16PtrFromString(dir)
	pArgs, _ := syscall.UTF16PtrFromString(args)
	pDesc, _ := syscall.UTF16PtrFromString(desc)
	pIcon, _ := syscall.UTF16PtrFromString(icon)
	pLink, _ := syscall.UTF16PtrFromString(link)

	if hr = comCall(shellLink, slSetPath, uintptr(unsafe.Pointer(pTarget))); failed(hr) {
		return hrError(hr)
	}
	if dir != "" {
		comCall(shellLink, slSetWorkingDirectory, uintptr(unsafe.Pointer(pDir)))
	}
	if args != "" {
		comCall(shellLink, slSetArguments, uintptr(unsafe.Pointer(pArgs)))
	}
	if desc != "" {
		comCall(shellLink, slSetDescription, uintptr(unsafe.Pointer(pDesc)))
	}
	if icon != "" {
		comCall(shellLink, slSetIconLocation, uintptr(unsafe.Pointer(pIcon)), uintptr(iconIndex))
	}
	if hotkey != 0 {
		comCall(shellLink, slSetHotkey, uintptr(hotkey))
	}
	comCall(shellLink, slSetShowCmd, uintptr(show))

	var persistFile uintptr
	if hr = comCall(shellLink, vtQueryInterface, uintptr(unsafe.Pointer(&iidIPersistFile)), uintptr(unsafe.Pointer(&persistFile))); failed(hr) {
		return hrError(hr)
	}
	defer comCall(persistFile, vtRelease)
	hr = comCall(persistFile, pfSave, uintptr(unsafe.Pointer(pLink)), 1)
	runtime.KeepAlive(pTarget)
	runtime.KeepAlive(pDir)
	runtime.KeepAlive(pArgs)
	runtime.KeepAlive(pDesc)
	runtime.KeepAlive(pIcon)
	runtime.KeepAlive(pLink)
	if failed(hr) {
		return hrError(hr)
	}
	return nil
}

// ------------------------------------------------------------------ Download ------------------------------------------------------------------

// downloadErrorText explains the most common urlmon error codes.
func downloadErrorText(hr uint32) string {
	switch hr {
	case 0x800C0002:
		return " (invalid URL)"
	case 0x800C0004:
		return " (cannot connect to the server)"
	case 0x800C0005:
		return " (resource not found: no connection, name resolution or proxy problem, or the URL does not exist)"
	case 0x800C0006:
		return " (object not found on the server, e.g. HTTP 404)"
	case 0x800C0007:
		return " (data not available)"
	case 0x800C0008:
		return " (download failure)"
	case 0x800C0009:
		return " (authentication required, for example by the proxy)"
	case 0x800C000B:
		return " (connection timeout)"
	case 0x800C000D:
		return " (unknown protocol)"
	case 0x800C0014:
		return " (redirect failed, for example to an address that cannot be downloaded)"
	case 0x800C0019:
		return " (invalid certificate)"
	case 0x800C000E:
		return " (security problem, e.g. a certificate or TLS error)"
	}
	return ""
}

// downloadAction: Download,<url>,<file>. Uses the Windows download function (urlmon), so the exe stays small.
// It follows the Internet Options proxy settings of the user; proxy.go adds the proxy logging and,
// after a failure, a diagnostic check (proxy for this URL and HTTP status code).
// Like AutoHotkey, "*0 " before the URL forces a new download instead of using the Internet cache.
func downloadAction(f []string) {
	url := strings.TrimSpace(field(f, 1))
	file := localPath(transForm(field(f, 2)))
	log(logInfo, "Download '"+url+"' for file: "+file)

	if strings.HasPrefix(url, "*0 ") {
		url = strings.TrimSpace(url[3:])
		if p, err := syscall.UTF16PtrFromString(url); err == nil {
			procDeleteUrlCacheEntryW.Call(uintptr(unsafe.Pointer(p)))
		}
	}
	if url == "" || file == "" {
		log(logWarn, "Download failed: URL and file name are required.")
		return
	}
	proxy := logProxySettings()
	pURL, _ := syscall.UTF16PtrFromString(url)
	pFile, _ := syscall.UTF16PtrFromString(file)
	hr, _, _ := procURLDownloadToFileW.Call(0, uintptr(unsafe.Pointer(pURL)), uintptr(unsafe.Pointer(pFile)), 0, 0)
	if hr != 0 {
		log(logWarn, "Download failed with Error: "+hrError(hr).Error()+downloadErrorText(uint32(hr)))
		diagnoseDownload(proxy, url)
		return
	}
	info, err := os.Stat(file)
	if err != nil {
		log(logWarn, "Download failed: '"+file+"' not found after the download.")
		return
	}
	log(logInfo, "Download successfully executed ("+strconv.FormatInt(info.Size(), 10)+" bytes).")
}
