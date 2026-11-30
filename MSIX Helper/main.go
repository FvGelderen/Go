//go:build windows

// MSIX Helper (Go) - step 15: links as Target and paths relative to the helper folder (paths.go)
//
// Flow (same as the AutoHotkey version):
//  1. Detect the MSIX package identity and read AppUserModelId -> PackageFamilyName + AppId.
//     Outside a package the first command line argument is used as AppId (handy for testing).
//  2. Logging is enabled only when %TEMP%\<PackageFamilyName>.log already exists.
//     The helper never creates the log file itself, so logging is switched on by creating an empty file.
//  3. Pick the INI file: %TEMP%\<PackageFamilyName>.ini if it exists, otherwise <exe folder>\<exe name>.ini
//  4. Read the [<AppId>] section:
//       Target=      program, document or link (https://, mailto:, ...) to start (required).
//                    A relative path is relative to the folder of this exe (see paths.go).
//       WorkingDir=  working directory (default: folder of this exe)
//       Options=     Min, Max or Hide (optional)
//       Wait=1       wait for the target and return its exit code (optional)
//       SetEnv=      name of a section with Name=Value lines to set as environment variables (optional)
//       Param1..N    arguments when the helper is started without arguments
//       Arg1..N      arguments when the helper is started with arguments (those are appended)
//       PSF=1        start the target with PsfRuntime32/64.dll injected (needs config.json in the package root)
//       PreLaunch=   name of a script section executed before the target starts (optional)
//       PostExit=    name of a script section executed after the target stops (optional, implies Wait=1)
//       Progress=    Mouse (default), Center or None: progress window during PreLaunch, start and PostExit
//       SecondInstance= what a second start does while the first helper of this application is still running:
//                    Block (default): stop with exit code 89
//                    TargetOnly: start only the Target (SetEnv, Args/Params and PSF are used), no PreLaunch,
//                                PostExit and progress window, and do not wait (unless Wait=1)
//                    Full: run everything again, like a first start
//  5. %VARIABLES% and `x escapes in all values are translated (transForm in script.go).
//
// Only the Go standard library is used, which keeps the executable small and the build simple.
package main

import (
	"errors"
	"hash/fnv"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// version is set at build time by build.cmd: go build -ldflags "-X main.version=0.6.0.0"
// The same number is written into the version information of the exe, so log and file properties always match.
var version = "dev"

var productName = "MSIX Helper (Go) " + version

// Windows error codes used by the package (appmodel) APIs.
const (
	errorSuccess               = 0
	errorInsufficientBuffer    = 122
	appmodelErrorNoPackage     = 15700 // process has no package identity
	appmodelErrorNoApplication = 15703 // package identity, but no application identity
)

// MessageBox icons and ShowWindow values.
const (
	mbIconError         = 0x10
	mbIconWarning       = 0x30
	mbIconInformation   = 0x40
	startfUseShowWindow = 0x1
	swHide              = 0
	swShowMinNoActive   = 7
	swShowMaximized     = 3
)

// Process creation and memory constants used for the PSF injection.
const (
	createSuspended = 0x00000004
	memCommit       = 0x1000
	memReserve      = 0x2000
	memRelease      = 0x8000
	pageReadWrite   = 0x04
)

// Log levels, written exactly like the AutoHotkey version.
const (
	logInfo  = "[ INFO  ]"
	logWarn  = "[ WARN  ]"
	logError = "[ ERROR ]"
)

// Windows API functions are loaded lazily: the DLL and function are only looked up on first use.
var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	ntdll    = syscall.NewLazyDLL("ntdll.dll")

	procGetCurrentApplicationUserModelId = kernel32.NewProc("GetCurrentApplicationUserModelId")
	procGetCurrentPackageFullName        = kernel32.NewProc("GetCurrentPackageFullName")
	procGetCurrentPackagePath            = kernel32.NewProc("GetCurrentPackagePath")
	procGetPrivateProfileStringW         = kernel32.NewProc("GetPrivateProfileStringW")
	procGetPrivateProfileSectionW        = kernel32.NewProc("GetPrivateProfileSectionW")
	procGetLocalTime                     = kernel32.NewProc("GetLocalTime")
	procGetSystemDefaultUILanguage       = kernel32.NewProc("GetSystemDefaultUILanguage")
	procIsWow64Process                   = kernel32.NewProc("IsWow64Process")
	procVirtualAllocEx                   = kernel32.NewProc("VirtualAllocEx")
	procVirtualFreeEx                    = kernel32.NewProc("VirtualFreeEx")
	procWriteProcessMemory               = kernel32.NewProc("WriteProcessMemory")
	procQueueUserAPC                     = kernel32.NewProc("QueueUserAPC")
	procResumeThread                     = kernel32.NewProc("ResumeThread")
	procLoadLibraryW                     = kernel32.NewProc("LoadLibraryW")
	procCreateMutexW                     = kernel32.NewProc("CreateMutexW")

	shell32                  = syscall.NewLazyDLL("shell32.dll")
	ole32                    = syscall.NewLazyDLL("ole32.dll")
	procSHGetKnownFolderPath = shell32.NewProc("SHGetKnownFolderPath")
	procCoTaskMemFree        = ole32.NewProc("CoTaskMemFree")
	procGetUserNameW                     = advapi32.NewProc("GetUserNameW")
	procRtlGetVersion                    = ntdll.NewProc("RtlGetVersion")
	procMessageBoxW                      = user32.NewProc("MessageBoxW")
)

// PackageInfo holds the MSIX runtime information of the current process.
type PackageInfo struct {
	Packaged          bool
	AppUserModelId    string
	PackageFamilyName string
	AppId             string
	PackageFullName   string
	PackagePath       string
}

// logFile is the full path of the log file, or "" when logging is disabled.
var logFile string

func main() {
	exePath, _ := os.Executable()
	exeDir := parentDir(exePath)
	helperDir = exeDir
	args := os.Args[1:]

	info := getPackageInfo()
	if !info.Packaged {
		// Outside a package: first argument is the AppId (section name in the INI file).
		if len(args) == 0 {
			messageBox("No MSIX Application Id found!\n\nPlease make sure this process is running from the MSIX package "+
				"environment or add the Application Id section name that is present in the INI file as a startup parameter.", mbIconWarning)
			os.Exit(appmodelErrorNoApplication)
		}
		info.AppId = args[0]
		info.PackageFamilyName = args[0]
		info.PackagePath = exeDir
		args = args[1:]
	}

	// Logging is only enabled when the log file already exists.
	if p := os.TempDir() + `\` + info.PackageFamilyName + ".log"; fileExists(p) {
		logFile = p
	}

	// Environment variables for %VAR% expansion in the INI file and for the started process.
	os.Setenv("PackageFamilyName", info.PackageFamilyName)
	os.Setenv("AppId", info.AppId)
	os.Setenv("PackageFullName", info.PackageFullName)
	os.Setenv("PackagePath", info.PackagePath)
	os.Setenv("WorkingDir", exeDir)

	// Folder variables, same names and folders as in the AutoHotkey version (A_StartMenu, A_Programs, ...).
	for _, f := range userFolders {
		os.Setenv(f.Name, knownFolderPath(f.ID))
	}

	iniFile := selectIniFile(info.PackageFamilyName, exePath)
	section := info.AppId

	// One helper per application per user session (same as CreateSingleInstanceMutex in AutoHotkey).
	// SecondInstance= decides what a second start does while the first helper is still running.
	first, firstPid := createSingleInstanceMutex(info.AppUserModelId, exePath)
	secondMode := ""
	if !first {
		secondMode = secondInstanceMode(iniFile, section)
		if secondMode == "Block" {
			log(logWarn, productName+" is already running for Application Id: "+info.AppId+runningPid(firstPid)+
				". This instance stops with exit code 89 (SecondInstance=Block).")
			os.Exit(89)
		}
	}

	logEnvironment(info, exeDir, iniFile)
	progress := progressMode(iniFile, section)
	if secondMode != "" {
		log(logInfo, productName+" is already running for Application Id: "+info.AppId+runningPid(firstPid)+
			". This instance continues with SecondInstance="+secondMode+".")
	}
	targetOnly := secondMode == "TargetOnly"
	if targetOnly {
		progress = "None"
	}

	target := iniRead(iniFile, section, "Target", "")
	if target == "" {
		log(logError, "No target found for the MSIX Application Id: "+section)
		log(logWarn, "Please make sure the MSIX Application Id exist as a section and has a Target key value in the INI file: "+iniFile)
		logSeparator()
		messageBox("No target found for the MSIX Application Id: "+section+
			"\nPlease make sure the MSIX Application Id exist as a section and has a Target key value in the INI file:\n\n"+iniFile, mbIconWarning)
		os.Exit(1)
	}

	// Optional [SetEnv] section, set before the other values are expanded so they can be used there.
	if setEnvSection := iniRead(iniFile, section, "SetEnv", ""); setEnvSection != "" {
		log(logInfo, "[ Setting Session Environment Variables for section: "+setEnvSection+" ]")
		for _, line := range iniReadSection(iniFile, setEnvSection) {
			name, value, ok := strings.Cut(line, "=")
			name = strings.TrimSpace(name)
			if !ok || name == "" || strings.HasPrefix(name, ";") {
				continue
			}
			value = transForm(value)
			if err := os.Setenv(name, value); err != nil {
				log(logWarn, "Environment variable failed to set for '"+name+"' with value '"+value+"' Error: "+err.Error())
			} else {
				log(logInfo, "Environment variable successfully set for '"+name+"' with value: "+value)
			}
		}
	}

	// Progress window: shown when PreLaunch and the start of the Target take longer than progressDelay,
	// closed when the Target is ready for input.
	if progress != "Mouse" && !targetOnly {
		log(logInfo, "Progress window: "+progress)
	}
	startWindow := startProgress(progress, info)

	// PreLaunch runs before the target values are translated, so EnvSet in PreLaunch can change them.
	if preLaunch := iniRead(iniFile, section, "PreLaunch", ""); preLaunch != "" {
		if targetOnly {
			log(logInfo, "PreLaunch script section '"+preLaunch+"' is skipped (SecondInstance=TargetOnly).")
		} else {
			log(logInfo, "[ Performing PreLaunch script section: "+preLaunch+" ]")
			newScriptRunner(iniFile).run(preLaunch)
		}
	}

	// A link (https://, mailto:, ms-settings:, ...) is opened with its associated application.
	target = transForm(target)
	link := isURL(target)
	if !link {
		target = programPath(target)
	}
	workingDir := localPath(transForm(iniRead(iniFile, section, "WorkingDir", exeDir)))
	options := transForm(iniRead(iniFile, section, "Options", ""))
	postExit := iniRead(iniFile, section, "PostExit", "")
	if postExit != "" && targetOnly {
		log(logInfo, "PostExit script section '"+postExit+"' is skipped (SecondInstance=TargetOnly).")
		postExit = ""
	}
	wait := iniRead(iniFile, section, "Wait", "0") == "1" || postExit != "" // PostExit needs the target to stop first

	// Arguments: ArgN + command line arguments when started with arguments, otherwise ParamN.
	var params []string
	if len(args) > 0 {
		params = append(iniReadList(iniFile, section, "Arg"), args...)
	} else {
		params = iniReadList(iniFile, section, "Param")
	}
	cmdLine := buildCommandLine(target, params)

	// Package Support Framework: PsfRuntime is injected into the Target (never loaded in this helper).
	psfDll := ""
	if iniRead(iniFile, section, "PSF", "0") == "1" {
		if link {
			log(logWarn, "PSF=1 is ignored because the Target is a link (it is opened with its associated application).")
		} else if !info.Packaged {
			log(logWarn, "PSF=1 is ignored because this process is not running inside an MSIX package.")
		} else {
			dll := info.PackagePath + `\PsfRuntime` + bitness() + ".dll"
			switch {
			case !fileExists(dll):
				log(logError, "PSF runtime not found: "+dll+". Target will start without PSF.")
			case !fileExists(info.PackagePath + `\config.json`):
				log(logError, "PSF configuration file not found: "+info.PackagePath+`\config.json. Target will start without PSF.`)
			default:
				psfDll = dll
				log(logInfo, "PSF enabled. Runtime to inject into the Target: "+dll)
			}
		}
	}

	log(logInfo, "[ Executing target section: "+section+" ]")
	switch {
	case link:
		log(logInfo, "Open Target link: "+cmdLine)
	case wait:
		log(logInfo, "Run and wait for Target: "+cmdLine)
	default:
		log(logInfo, "Run Target: "+cmdLine)
	}
	log(logInfo, "Working directory: "+workingDir)
	if options != "" {
		log(logInfo, "Options: "+options)
	}

	var pid, exitCode uint32
	var err error
	hasProcess := true
	if link {
		pid, exitCode, hasProcess, err = shellExecuteFile(target, joinParams(params), workingDir, options, wait, startWindow.stopWhenReady)
	} else {
		pid, exitCode, err = startProcess(cmdLine, workingDir, options, psfDll, wait, startWindow.stopWhenReady)
		if err != nil && psfDll == "" && shellCandidate(err) && fileExists(target) && !isDir(target) {
			// Not a program (a document, for example): open it with its associated application.
			log(logInfo, "Target is not a program. It is opened with its associated application.")
			pid, exitCode, hasProcess, err = shellExecuteFile(target, joinParams(params), workingDir, options, wait, startWindow.stopWhenReady)
		}
	}
	startWindow.stop() // already closed when the Target started; closes it when the start failed
	if err != nil {
		log(logError, "Error: "+err.Error())
		log(logWarn, productName+" stopped with error.")
		logSeparator()
		messageBox("Failed to start:\n"+target+"\n\nWorking directory: "+workingDir+"\n\n"+err.Error(), mbIconError)
		os.Exit(1)
	}
	switch {
	case !hasProcess:
		log(logInfo, "Target successfully opened with its associated application (no process to wait for).")
		if postExit != "" {
			log(logInfo, "PostExit starts right away, because there is no Target process to wait for.")
		}
	case wait:
		log(logInfo, "Target with Process Id '"+utoa(pid)+"' stopped with return code: "+utoa(exitCode))
	default:
		log(logInfo, "Target with Process Id '"+utoa(pid)+"' started successfully.")
	}
	if postExit != "" {
		log(logInfo, "[ Performing PostExit script section: "+postExit+" ]")
		exitWindow := startProgress(progress, info)
		newScriptRunner(iniFile).run(postExit)
		exitWindow.stop()
	}
	log(logInfo, productName+" stopped successfully.")
	logSeparator()
	os.Exit(int(exitCode))
}

// ------------------------------------------------------------------ Single instance ------------------------------------------------------------------

// createSingleInstanceMutex creates a named mutex for this application. It returns first=false when another
// helper for the same application is already running in this user session, together with the Process Id
// of that first helper (0 when unknown).
//
//   - Inside a package the name is the AppUserModelId (<PackageFamilyName>!<AppId>), so different
//     applications in the same package can run at the same time.
//   - Outside a package a hash of the exe path is used, because a mutex name may not contain a backslash.
//     (The AutoHotkey version uses MD5; FNV is enough here and adds almost nothing to the exe size.)
//   - A name without "Global\" prefix is local to the user session, so other users are not affected.
//   - The first helper writes its Process Id into a small named shared memory block (<name>_PID),
//     so a second start can log which helper is already running.
//
// The handles are deliberately never closed: Windows releases them when this process exits.
// When the mutex cannot be created at all, the start is not blocked.
func createSingleInstanceMutex(aumid, exePath string) (first bool, firstPid uint32) {
	name := aumid
	if name == "" {
		hasher := fnv.New64a()
		hasher.Write([]byte(strings.ToLower(exePath)))
		name = "MSIXHelper_" + strconv.FormatUint(hasher.Sum64(), 16)
	}
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return true, 0
	}
	handle, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(namePtr)))
	if handle == 0 {
		return true, 0
	}
	first = callErr != syscall.ERROR_ALREADY_EXISTS
	if !first {
		syscall.CloseHandle(syscall.Handle(handle))
	}

	// Shared memory with the Process Id of the first helper.
	pidName, err := syscall.UTF16PtrFromString(name + "_PID")
	if err != nil {
		return first, 0
	}
	mapping, err := syscall.CreateFileMapping(syscall.InvalidHandle, nil, syscall.PAGE_READWRITE, 0, 4, pidName)
	if err != nil {
		return first, 0
	}
	view, err := syscall.MapViewOfFile(mapping, syscall.FILE_MAP_READ|syscall.FILE_MAP_WRITE, 0, 0, 4)
	if err != nil || view == 0 {
		syscall.CloseHandle(mapping)
		return first, 0
	}
	pid := (*uint32)(unsafe.Pointer(view))
	if first {
		*pid = uint32(os.Getpid()) // the mapping stays open as long as this helper runs
		return true, 0
	}
	firstPid = *pid
	syscall.UnmapViewOfFile(view)
	syscall.CloseHandle(mapping)
	return false, firstPid
}

// runningPid returns " (Process Id n)" for the log, or "" when the Process Id of the first helper is unknown.
func runningPid(pid uint32) string {
	if pid == 0 {
		return ""
	}
	return " (Process Id " + utoa(pid) + ")"
}

// secondInstanceMode reads SecondInstance= from the INI section: Block (default), TargetOnly or Full.
func secondInstanceMode(iniFile, section string) string {
	value := transForm(iniRead(iniFile, section, "SecondInstance", ""))
	switch strings.ToLower(value) {
	case "targetonly", "target":
		return "TargetOnly"
	case "full", "allow", "1":
		return "Full"
	case "", "block", "0":
		return "Block" // not set or empty: Block (default)
	default:
		log(logWarn, "Unknown SecondInstance value '"+value+"' (use Block, TargetOnly or Full). Block is used.")
		return "Block"
	}
}

// ------------------------------------------------------------------ Folder variables ------------------------------------------------------------------

// GUID is the Windows GUID structure, used here for the KNOWNFOLDERID values.
type GUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// userFolders: environment variable name + KNOWNFOLDERID of the current user's folder.
// These are the same folders AutoHotkey returns for A_StartMenu, A_Programs, A_Desktop, A_Startup and A_MyDocuments.
var userFolders = []struct {
	Name string
	ID   GUID
}{
	{"StartMenuDir", GUID{0x625B53C3, 0xAB48, 0x4EC1, [8]byte{0xBA, 0x1F, 0xA1, 0xEF, 0x41, 0x46, 0xFC, 0x19}}}, // FOLDERID_StartMenu
	{"ProgramsDir", GUID{0xA77F5D77, 0x2E2B, 0x44C3, [8]byte{0xA6, 0xA2, 0xAB, 0xA6, 0x01, 0x05, 0x4A, 0x51}}},  // FOLDERID_Programs
	{"DesktopDir", GUID{0xB4BFCC3A, 0xDB2C, 0x424C, [8]byte{0xB0, 0x29, 0x7F, 0xE9, 0x9A, 0x87, 0xC6, 0x41}}},   // FOLDERID_Desktop
	{"StartupDir", GUID{0xB97D20BB, 0xF46A, 0x4C97, [8]byte{0xBA, 0x10, 0x5E, 0x36, 0x08, 0x43, 0x08, 0x54}}},   // FOLDERID_Startup
	{"DocumentsDir", GUID{0xFDD39AD0, 0x238F, 0x46AF, [8]byte{0xAD, 0xB4, 0x6C, 0x85, 0x48, 0x03, 0x69, 0xC7}}}, // FOLDERID_Documents
}

// knownFolderPath returns the path of a known folder with SHGetKnownFolderPath, or "" when it fails.
// Windows allocates the returned string; it must be released with CoTaskMemFree.
// Redirected folders (e.g. Documents in OneDrive or on a network share) return the redirected path.
func knownFolderPath(id GUID) string {
	var p *uint16
	hr, _, _ := procSHGetKnownFolderPath.Call(uintptr(unsafe.Pointer(&id)), 0, 0, uintptr(unsafe.Pointer(&p)))
	if p == nil {
		return ""
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	if hr != 0 { // S_OK = 0
		return ""
	}
	// Count the characters up to the terminating zero, then convert to a Go string.
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}

// ------------------------------------------------------------------ Logging ------------------------------------------------------------------

// log appends one line: "dd-MM-yyyy HH:mm:ss<TAB>[ LEVEL ]<TAB>message".
// The file is opened per line (like FileAppend in AutoHotkey), so it is never locked while the target runs.
func log(level, msg string) {
	if logFile == "" {
		return
	}
	f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_APPEND, 0) // no O_CREATE: a deleted log file stays deleted
	if err != nil {
		return
	}
	f.WriteString(timestamp() + "\t" + level + "\t" + msg + "\r\n")
	f.Close()
}

// logSeparator writes the closing line that separates the runs in the log file.
func logSeparator() {
	if logFile == "" {
		return
	}
	f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return
	}
	// 19 dashes = length of the timestamp "dd-MM-yyyy HH:mm:ss", 9 = length of "[ LEVEL ]"
	f.WriteString(strings.Repeat("-", 19) + "\t---------\t" + strings.Repeat("-", 124) + "\r\n")
	f.Close()
}

// logEnvironment writes the system, user and MSIX properties at the start of a run.
func logEnvironment(info PackageInfo, exeDir, iniFile string) {
	if logFile == "" {
		return
	}
	computerName, _ := syscall.ComputerName()
	log(logInfo, productName+" started for Application Id: "+info.AppId)
	log(logInfo, "Computer name: "+computerName)
	log(logInfo, "Operating System version: "+osVersion()+" (64-bit="+boolToStr(is64BitOS())+")")
	log(logInfo, "Operating System language code: "+osLanguage())
	log(logInfo, "User name: "+userName())
	log(logInfo, "Helper architecture: "+bitness()+"-bit (Process Id "+strconv.Itoa(os.Getpid())+")")
	log(logInfo, "Working directory: "+exeDir)
	if info.Packaged {
		log(logInfo, "MSIX PackagePath: "+info.PackagePath)
		log(logInfo, "MSIX PackageFullName: "+info.PackageFullName)
		log(logInfo, "MSIX PackageFamilyName: "+info.PackageFamilyName)
		log(logInfo, "MSIX AppId: "+info.AppId)
	} else {
		log(logWarn, "Not running inside an MSIX package. Application Id taken from the startup parameter: "+info.AppId)
	}
	log(logInfo, "INI file: "+iniFile)
	for _, f := range userFolders {
		if value := os.Getenv(f.Name); value != "" {
			log(logInfo, "Folder variable "+f.Name+": "+value)
		} else {
			log(logWarn, "Folder variable "+f.Name+" could not be determined.")
		}
	}
}

// timestamp returns the local time as dd-MM-yyyy HH:mm:ss (GetLocalTime, so no time package is needed).
func timestamp() string {
	var st [8]uint16 // SYSTEMTIME: Year, Month, DayOfWeek, Day, Hour, Minute, Second, Milliseconds
	procGetLocalTime.Call(uintptr(unsafe.Pointer(&st[0])))
	return pad2(st[3]) + "-" + pad2(st[1]) + "-" + strconv.Itoa(int(st[0])) + " " +
		pad2(st[4]) + ":" + pad2(st[5]) + ":" + pad2(st[6])
}

// osVersion returns major.minor.build like A_OSVersion. RtlGetVersion is used because
// GetVersionEx reports a lower version to programs without a compatibility manifest.
func osVersion() string {
	var vi struct {
		Size, Major, Minor, Build, Platform uint32
		CSDVersion                          [128]uint16
	}
	vi.Size = uint32(unsafe.Sizeof(vi))
	procRtlGetVersion.Call(uintptr(unsafe.Pointer(&vi)))
	return utoa(vi.Major) + "." + utoa(vi.Minor) + "." + utoa(vi.Build)
}

// is64BitOS: a 64-bit helper always runs on a 64-bit OS; a 32-bit helper checks whether it runs under WOW64.
func is64BitOS() bool {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		return true
	}
	var wow64 int32
	h, _ := syscall.GetCurrentProcess()
	procIsWow64Process.Call(uintptr(h), uintptr(unsafe.Pointer(&wow64)))
	return wow64 != 0
}

// osLanguage returns the system UI language as a 4 digit hex code, like A_Language (e.g. 0409, 0413).
func osLanguage() string {
	lang, _, _ := procGetSystemDefaultUILanguage.Call()
	s := strings.ToUpper(strconv.FormatUint(uint64(lang&0xFFFF), 16))
	return strings.Repeat("0", 4-len(s)) + s
}

func userName() string {
	buf := make([]uint16, 257)
	n := uint32(len(buf))
	if r, _, _ := procGetUserNameW.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// bitness returns "64" for the 64-bit build and "32" for the 32-bit build of this helper.
func bitness() string {
	return strconv.Itoa(int(unsafe.Sizeof(uintptr(0)) * 8))
}

func pad2(v uint16) string {
	if v < 10 {
		return "0" + strconv.Itoa(int(v))
	}
	return strconv.Itoa(int(v))
}

func utoa(v uint32) string { return strconv.FormatUint(uint64(v), 10) }

func boolToStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// ------------------------------------------------------------------ INI file ------------------------------------------------------------------

// selectIniFile returns %TEMP%\<PackageFamilyName>.ini when it exists, otherwise <exe folder>\<exe name>.ini
func selectIniFile(packageFamilyName, exePath string) string {
	tempIni := os.TempDir() + `\` + packageFamilyName + ".ini"
	if fileExists(tempIni) {
		return tempIni
	}
	return strings.TrimSuffix(exePath, ".exe") + ".ini"
}

// iniRead reads one value with GetPrivateProfileStringW (the same API AutoHotkey's IniRead uses).
func iniRead(file, section, key, def string) string {
	f, _ := syscall.UTF16PtrFromString(file)
	s, _ := syscall.UTF16PtrFromString(section)
	k, _ := syscall.UTF16PtrFromString(key)
	d, _ := syscall.UTF16PtrFromString(def)
	for size := 1024; size <= 1<<20; size *= 4 {
		buf := make([]uint16, size)
		n, _, _ := procGetPrivateProfileStringW.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(k)),
			uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&buf[0])), uintptr(size), uintptr(unsafe.Pointer(f)))
		if int(n) < size-1 { // value fits in the buffer
			return strings.TrimSpace(syscall.UTF16ToString(buf[:n]))
		}
	}
	return def
}

// iniReadList reads Prefix1, Prefix2, ... until the first empty value. Values are expanded.
func iniReadList(file, section, prefix string) []string {
	var list []string
	for i := 1; ; i++ {
		v := iniRead(file, section, prefix+strconv.Itoa(i), "")
		if v == "" {
			return list
		}
		list = append(list, transForm(v))
	}
}

// iniReadSection returns all "Name=Value" lines of a section (GetPrivateProfileSectionW).
func iniReadSection(file, section string) []string {
	f, _ := syscall.UTF16PtrFromString(file)
	s, _ := syscall.UTF16PtrFromString(section)
	for size := 4096; size <= 1<<20; size *= 4 {
		buf := make([]uint16, size)
		n, _, _ := procGetPrivateProfileSectionW.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(&buf[0])),
			uintptr(size), uintptr(unsafe.Pointer(f)))
		if int(n) < size-2 { // section fits in the buffer
			// The result is a list of null terminated strings: "Name=Value\0Name=Value\0\0"
			var lines []string
			start := 0
			for i := 0; i <= int(n) && i < size; i++ {
				if buf[i] == 0 {
					if line := strings.TrimSpace(syscall.UTF16ToString(buf[start:i])); line != "" {
						lines = append(lines, line)
					}
					start = i + 1
				}
			}
			return lines
		}
	}
	return nil
}

// ------------------------------------------------------------------ MSIX package ------------------------------------------------------------------

// getPackageInfo reads the package identity of the current process.
func getPackageInfo() PackageInfo {
	var info PackageInfo
	aumid, rc := queryString(procGetCurrentApplicationUserModelId)
	if rc != errorSuccess {
		return info // not packaged (15700) or packaged without application identity (15703)
	}
	info.Packaged = true
	info.AppUserModelId = aumid
	// AUMID format: <PackageFamilyName>!<AppId>
	if i := strings.LastIndexByte(aumid, '!'); i >= 0 {
		info.PackageFamilyName = aumid[:i]
		info.AppId = aumid[i+1:]
	}
	info.PackageFullName, _ = queryString(procGetCurrentPackageFullName)
	info.PackagePath, _ = queryString(procGetCurrentPackagePath)
	return info
}

// queryString calls an appmodel API with the signature
//
//	LONG Func(UINT32* length, PWSTR buffer)
//
// First call asks for the required length, second call fills the buffer.
func queryString(proc *syscall.LazyProc) (string, uint32) {
	if proc.Find() != nil {
		return "", appmodelErrorNoPackage // API not available (Windows 7)
	}
	var length uint32
	rc, _, _ := proc.Call(uintptr(unsafe.Pointer(&length)), 0)
	if rc != errorInsufficientBuffer {
		return "", uint32(rc)
	}
	buf := make([]uint16, length)
	rc, _, _ = proc.Call(uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buf[0])))
	if rc != errorSuccess {
		return "", uint32(rc)
	}
	return syscall.UTF16ToString(buf), errorSuccess
}

// ------------------------------------------------------------------ Starting the target ------------------------------------------------------------------

// buildCommandLine: quoted target + arguments. Like the AutoHotkey version an argument is only
// wrapped in quotes when it contains a space and is not quoted yet; other text is passed as is.
func buildCommandLine(target string, params []string) string {
	cmdLine := quoteIfNeeded(target)
	for _, p := range params {
		cmdLine += " " + quoteIfNeeded(p)
	}
	return cmdLine
}

// startProcess starts the command line with CreateProcess and optionally waits for its exit code.
// When psfDll is set, the PSF runtime is injected into the target before it runs (see injectPsf).
// Returns the process id, the exit code (0 when not waiting) and an error.
// started (optional) is called with the process handle right after the process is running.
func startProcess(cmdLine, workingDir, options, psfDll string, wait bool, started func(syscall.Handle)) (uint32, uint32, error) {
	cmdLinePtr, err := syscall.UTF16PtrFromString(cmdLine)
	if err != nil {
		return 0, 0, err
	}
	var dirPtr *uint16
	if workingDir != "" {
		if dirPtr, err = syscall.UTF16PtrFromString(workingDir); err != nil {
			return 0, 0, err
		}
	}

	var si syscall.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	for _, opt := range strings.Fields(strings.ToLower(options)) {
		switch opt {
		case "hide":
			si.Flags, si.ShowWindow = startfUseShowWindow, swHide
		case "min":
			si.Flags, si.ShowWindow = startfUseShowWindow, swShowMinNoActive
		case "max":
			si.Flags, si.ShowWindow = startfUseShowWindow, swShowMaximized
		}
	}
	var pi syscall.ProcessInformation

	var flags uint32
	if psfDll != "" {
		flags = createSuspended // the target must not run before PsfRuntime is queued
	}
	if err = syscall.CreateProcess(nil, cmdLinePtr, nil, nil, false, flags, nil, dirPtr, &si, &pi); err != nil {
		return 0, 0, err
	}
	defer syscall.CloseHandle(pi.Process)

	if psfDll != "" {
		if err := injectPsf(pi.Process, pi.Thread, psfDll); err != nil {
			log(logWarn, "PSF injection failed: "+err.Error()+" Target starts without PSF.")
		} else {
			log(logInfo, "PSF runtime injected into Target with Process Id '"+utoa(pi.ProcessId)+"'.")
		}
		// Always resume, also when the injection failed, otherwise the target stays suspended forever.
		procResumeThread.Call(uintptr(pi.Thread))
	}
	syscall.CloseHandle(pi.Thread)
	if started != nil {
		started(pi.Process)
	}

	if !wait {
		return pi.ProcessId, 0, nil
	}
	if _, err = syscall.WaitForSingleObject(pi.Process, syscall.INFINITE); err != nil {
		return pi.ProcessId, 0, err
	}
	var exitCode uint32
	err = syscall.GetExitCodeProcess(pi.Process, &exitCode)
	return pi.ProcessId, exitCode, err
}

// injectPsf queues LoadLibraryW(<PsfRuntime dll>) as an APC on the main thread of the suspended target.
//
// Why this works like PsfLauncher:
//   - PsfRuntime must be loaded BEFORE the entry point of the target runs. On load it hooks that entry point
//     and only loads the fixups from config.json when the hook fires. (Loading it later crashes the process.)
//   - A queued APC runs when the resumed main thread finishes the process initialization in ntdll,
//     before the entry point of the executable is called.
//
// The address of LoadLibraryW in this helper is also valid in the target, because kernel32.dll is loaded
// at the same address in every process of the same bitness (per boot). That is why both must have the same bitness.
func injectPsf(hProcess, hThread syscall.Handle, dll string) error {
	var selfWow64, targetWow64 int32
	self, _ := syscall.GetCurrentProcess()
	procIsWow64Process.Call(uintptr(self), uintptr(unsafe.Pointer(&selfWow64)))
	procIsWow64Process.Call(uintptr(hProcess), uintptr(unsafe.Pointer(&targetWow64)))
	if selfWow64 != targetWow64 {
		other := "32"
		if bitness() == "32" {
			other = "64"
		}
		return errors.New("Target has a different bitness than this helper. Use the " + other + "-bit MSIX Helper for this Target.")
	}

	// Write the dll path (UTF-16 with terminating zero) into the memory of the target.
	path, err := syscall.UTF16FromString(dll)
	if err != nil {
		return err
	}
	size := uintptr(len(path) * 2)
	remote, _, callErr := procVirtualAllocEx.Call(uintptr(hProcess), 0, size, memCommit|memReserve, pageReadWrite)
	if remote == 0 {
		return errors.New("VirtualAllocEx: " + callErr.Error())
	}
	free := func() { procVirtualFreeEx.Call(uintptr(hProcess), remote, 0, memRelease) }

	r, _, callErr := procWriteProcessMemory.Call(uintptr(hProcess), remote, uintptr(unsafe.Pointer(&path[0])), size, 0)
	if r == 0 {
		free()
		return errors.New("WriteProcessMemory: " + callErr.Error())
	}

	// Queue LoadLibraryW(remote) on the main thread. LoadLibraryW and an APC routine both take one pointer-sized argument.
	if err := procLoadLibraryW.Find(); err != nil {
		free()
		return err
	}
	r, _, callErr = procQueueUserAPC.Call(procLoadLibraryW.Addr(), uintptr(hThread), remote)
	if r == 0 {
		free()
		return errors.New("QueueUserAPC: " + callErr.Error())
	}
	return nil // the memory stays allocated: LoadLibraryW reads the path when the APC runs
}

// ------------------------------------------------------------------ Helpers ------------------------------------------------------------------

func quoteIfNeeded(s string) string {
	if strings.ContainsAny(s, " \t") && !strings.HasPrefix(s, `"`) {
		return `"` + s + `"`
	}
	return s
}

func isAbsolute(p string) bool {
	return (len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')) || strings.HasPrefix(p, `\\`)
}

func parentDir(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i > 0 {
		return p[:i]
	}
	return ""
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// messageBox shows a dialog. Needed because the exe is built as a GUI app (no console window).
func messageBox(text string, icon uintptr) {
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(productName)
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), icon)
}
