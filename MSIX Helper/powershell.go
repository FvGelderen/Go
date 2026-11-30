//go:build windows

// powershell.go - Powershell action for the PreLaunch and PostExit scripts.
//
//	Powershell,<command or .ps1 file>[,<working dir>]
//
// PowerShell runs INSIDE the helper process, so inside the MSIX container, without powershell.exe:
//  1. mscoree.dll -> CLRCreateInstance -> ICLRMetaHost -> runtime v4.0.30319 -> ICLRRuntimeHost (started once).
//  2. ICLRRuntimeHost::ExecuteInDefaultAppDomain calls MSIXHelper.PowerShellHost.Run in MSIXHelperPS.dll
//     (next to the helper exe, built by build.cmd from MSIXHelperPS.cs).
//  3. That method runs the script in a PowerShell 5.1 runspace and returns the output in the
//     environment variable MSIXHELPER_PSOUTPUT (one "<type>:<text>" entry per line).
//
// Because the script runs in this process:
//   - %VARIABLES% from SetEnv/EnvSet/RegRead etc. are available as $env:NAME
//   - $env:NAME = 'value' in the script is available afterwards as %NAME% for the next actions and the target
//
// Parameters (same as the AutoHotkey version):
//   - A command ending in .ps1 is a script file: its content is read and executed (no execution policy check).
//   - In a command " \n " becomes a line break, so a short multi-line script fits on one INI line.
//   - The command may contain commas: the last parameter is only used as working directory when it is
//     empty or an existing folder.
package main

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var (
	mscoree               = syscall.NewLazyDLL("mscoree.dll")
	procCLRCreateInstance = mscoree.NewProc("CLRCreateInstance")

	clsidCLRMetaHost    = GUID{0x9280188D, 0x0E8E, 0x4867, [8]byte{0xB3, 0x0C, 0x7F, 0xA8, 0x38, 0x84, 0xE8, 0xDE}}
	iidICLRMetaHost     = GUID{0xD332DB9E, 0xB9B3, 0x4125, [8]byte{0x82, 0x07, 0xA1, 0x48, 0x84, 0xF5, 0x32, 0x16}}
	iidICLRRuntimeInfo  = GUID{0xBD39D1D2, 0xBA2F, 0x486A, [8]byte{0x89, 0xB0, 0xB4, 0xB0, 0xCB, 0x46, 0x68, 0x91}}
	clsidCLRRuntimeHost = GUID{0x90F1A06E, 0x7712, 0x4762, [8]byte{0x86, 0xB5, 0x7A, 0x5E, 0xBA, 0x6B, 0xDB, 0x02}}
	iidICLRRuntimeHost  = GUID{0x90F1A06C, 0x7712, 0x4762, [8]byte{0x86, 0xB5, 0x7A, 0x5E, 0xBA, 0x6B, 0xDB, 0x02}}
	clrHost             uintptr // ICLRRuntimeHost, started once (a CLR can not be unloaded)

	// out parameters of the COM calls: a package variable never moves (a goroutine stack can)
	clrOut struct {
		metaHost, runtimeInfo, runtimeHost uintptr
		result                             uint32
	}
)

const (
	psAssemblyName = "MSIXHelperPS.dll"
	psTypeName     = "MSIXHelper.PowerShellHost"
	psMethodName   = "Run"
	psOutputVar    = "MSIXHELPER_PSOUTPUT"
	clrVersion     = "v4.0.30319"
)

// vtable indexes of the CLR hosting interfaces (metahost.h / mscoree.h)
const (
	comRelease                           = 2
	metaHostGetRuntime                   = 3
	runtimeInfoGetInterface              = 9
	runtimeHostStart                     = 3
	runtimeHostExecuteInDefaultAppDomain = 11
)

// powershellAction: Powershell,<command or .ps1 file>[,<working dir>]
func powershellAction(f []string) {
	params := f[1:]
	workingDir := ""
	if len(params) >= 2 {
		if last := localPath(transForm(params[len(params)-1])); last == "" || isDir(last) {
			workingDir = last
			params = params[:len(params)-1]
		}
	}
	command := transForm(strings.Join(params, ","))
	log(logInfo, "Execute Powershell command: "+command)
	log(logInfo, "Working directory: "+workingDir)

	script := command
	if strings.EqualFold(fileExt(command), ".ps1") {
		command = localPath(command) // a relative .ps1 file is taken from the helper folder
		data, err := os.ReadFile(command)
		if err != nil {
			log(logWarn, "Reading Powershell script failed with Error: "+err.Error())
			return
		}
		script, _ = decodeText(data)
	} else {
		script = strings.ReplaceAll(script, " \\n ", "\r\n")
	}
	if strings.TrimSpace(script) == "" {
		log(logWarn, "Powershell command is empty. Nothing to execute.")
		return
	}

	exe, _ := os.Executable()
	assembly := parentDir(exe) + `\` + psAssemblyName
	if !fileExists(assembly) {
		log(logWarn, "Powershell is not available: "+assembly+" not found.")
		return
	}

	code, err := runPowershell(assembly, workingDir+"\x1F"+script)
	if err != nil {
		log(logWarn, "Powershell failed with Error: "+err.Error())
		return
	}
	output, _ := syscall.Getenv(psOutputVar)
	syscall.Unsetenv(psOutputVar)
	logPowershellOutput(output)

	switch code {
	case 0:
		log(logInfo, "Powershell command successfully executed.")
	case 1:
		log(logWarn, "Powershell command executed with error(s).")
	case 2:
		log(logWarn, "Powershell command stopped with error.")
	default:
		log(logWarn, "Powershell command stopped with return code: "+strconv.Itoa(int(code)))
	}
}

// runPowershell starts the CLR (first time only) and calls PowerShellHost.Run in MSIXHelperPS.dll.
func runPowershell(assembly, argument string) (uint32, error) {
	// The CLR attaches itself to the calling thread: keep this goroutine on one OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	host, err := clrRuntimeHost()
	if err != nil {
		return 0, err
	}
	pAssembly, _ := syscall.UTF16PtrFromString(assembly)
	pType, _ := syscall.UTF16PtrFromString(psTypeName)
	pMethod, _ := syscall.UTF16PtrFromString(psMethodName)
	pArgument, err := syscall.UTF16PtrFromString(argument)
	if err != nil {
		return 0, textError("the command contains a NUL character")
	}
	syscall.Unsetenv(psOutputVar)
	clrOut.result = 0
	hr := comCall(host, runtimeHostExecuteInDefaultAppDomain,
		uintptr(unsafe.Pointer(pAssembly)), uintptr(unsafe.Pointer(pType)),
		uintptr(unsafe.Pointer(pMethod)), uintptr(unsafe.Pointer(pArgument)),
		uintptr(unsafe.Pointer(&clrOut.result)))
	runtime.KeepAlive(pAssembly)
	runtime.KeepAlive(pType)
	runtime.KeepAlive(pMethod)
	runtime.KeepAlive(pArgument)
	if failed(hr) {
		return 0, clrError(hr)
	}
	return clrOut.result, nil
}

// clrRuntimeHost loads and starts the .NET Framework 4 runtime in this process (once).
func clrRuntimeHost() (uintptr, error) {
	if clrHost != 0 {
		return clrHost, nil
	}
	if procCLRCreateInstance.Find() != nil {
		return 0, textError(".NET Framework 4 is not installed (mscoree.dll CLRCreateInstance not found)")
	}
	r, _, _ := procCLRCreateInstance.Call(uintptr(unsafe.Pointer(&clsidCLRMetaHost)),
		uintptr(unsafe.Pointer(&iidICLRMetaHost)), uintptr(unsafe.Pointer(&clrOut.metaHost)))
	if failed(r) {
		return 0, textError("CLRCreateInstance failed: " + hrError(r).Error())
	}
	defer comCall(clrOut.metaHost, comRelease)

	version, _ := syscall.UTF16PtrFromString(clrVersion)
	r = comCall(clrOut.metaHost, metaHostGetRuntime, uintptr(unsafe.Pointer(version)),
		uintptr(unsafe.Pointer(&iidICLRRuntimeInfo)), uintptr(unsafe.Pointer(&clrOut.runtimeInfo)))
	runtime.KeepAlive(version)
	if failed(r) {
		return 0, textError(".NET runtime " + clrVersion + " not found: " + hrError(r).Error())
	}
	defer comCall(clrOut.runtimeInfo, comRelease)

	r = comCall(clrOut.runtimeInfo, runtimeInfoGetInterface, uintptr(unsafe.Pointer(&clsidCLRRuntimeHost)),
		uintptr(unsafe.Pointer(&iidICLRRuntimeHost)), uintptr(unsafe.Pointer(&clrOut.runtimeHost)))
	if failed(r) {
		return 0, textError("loading the .NET runtime failed: " + hrError(r).Error())
	}
	if r = comCall(clrOut.runtimeHost, runtimeHostStart); failed(r) {
		comCall(clrOut.runtimeHost, comRelease)
		return 0, textError("starting the .NET runtime failed: " + hrError(r).Error())
	}
	clrHost = clrOut.runtimeHost
	log(logInfo, "Powershell host started (.NET "+clrVersion+", "+bitness()+"-bit).")
	return clrHost, nil
}

// clrError explains the most common HRESULTs of ExecuteInDefaultAppDomain.
func clrError(hr uintptr) error {
	text := hrError(hr).Error()
	switch uint32(hr) {
	case 0x80070002, 0x80131621:
		text += " (" + psAssemblyName + " or System.Management.Automation could not be loaded)"
	case 0x8007000B, 0x80131018:
		text += " (" + psAssemblyName + " is not a valid .NET assembly)"
	case 0x80131522:
		text += " (type " + psTypeName + " not found in " + psAssemblyName + ")"
	case 0x80131513:
		text += " (method " + psMethodName + " not found in " + psAssemblyName + ")"
	}
	return textError(text)
}

// logPowershellOutput writes the collected PowerShell streams to the log, in the order they were written.
func logPowershellOutput(output string) {
	for _, line := range strings.Split(output, "\n") {
		if len(line) < 2 || line[1] != ':' {
			continue
		}
		text := strings.TrimRight(line[2:], " \t")
		if text == "" {
			continue // blank lines of formatted tables and lists
		}
		switch line[0] {
		case 'O', 'I':
			log(logInfo, "Powershell: "+text)
		case 'V':
			log(logInfo, "Powershell verbose: "+text)
		case 'W':
			log(logWarn, "Powershell warning: "+text)
		case 'E':
			log(logWarn, "Powershell error: "+text)
		case 'X':
			log(logWarn, "Powershell stopped with Error: "+text)
		}
	}
}

// fileExt returns the extension of a path including the dot, e.g. ".ps1".
func fileExt(p string) string {
	for i := len(p) - 1; i >= 0 && p[i] != '\\' && p[i] != '/'; i-- {
		if p[i] == '.' {
			return p[i:]
		}
	}
	return ""
}
