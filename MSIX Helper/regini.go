//go:build windows

// regini.go - registry and INI file actions for the PreLaunch and PostExit scripts.
//
//	RegRead,<key>,<value name>[,<default>][,<variable>]        -> sets environment variable <variable> (default: <value name>)
//	RegWrite,<type>,<key>,<value name>,<value>       -> REG_SZ, REG_EXPAND_SZ, REG_MULTI_SZ, REG_DWORD, REG_QWORD, REG_BINARY
//	RegDelete,<key>[,<value name>]                   -> without value name the key and all sub keys are deleted
//	IniRead,<file>,<section>,<key>[,<default>][,<variable>]   -> sets environment variable <variable> (default: <key>)
//	IniWrite,<value>,<file>,<section>,<key>
//	IniDelete,<file>,<section>[,<key>]               -> without key the whole section is deleted
//
// Registry keys start with HKCR, HKCU, HKLM, HKU or HKCC (short or long name). Like AutoHotkey, a root key
// may end with 32 or 64 (e.g. HKLM64) to select the 32-bit or 64-bit registry view.
// An empty value name means the (Default) value of the key.
package main

import (
	"encoding/binary"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

var (
	procRegCreateKeyExW            = advapi32.NewProc("RegCreateKeyExW")
	procRegSetValueExW             = advapi32.NewProc("RegSetValueExW")
	procRegDeleteValueW            = advapi32.NewProc("RegDeleteValueW")
	procRegDeleteTreeW             = advapi32.NewProc("RegDeleteTreeW")
	procRegDeleteKeyExW            = advapi32.NewProc("RegDeleteKeyExW")
	procWritePrivateProfileStringW = kernel32.NewProc("WritePrivateProfileStringW")
)

const (
	regSZ       = 1
	regExpandSZ = 2
	regBinary   = 3
	regDWORD    = 4
	regMultiSZ  = 7
	regQWORD    = 11

	keyQueryValue      = 0x0001
	keySetValue        = 0x0002
	keyEnumerateSubKey = 0x0008
	keyWow64_64        = 0x0100
	keyWow64_32        = 0x0200
	accessDelete       = 0x00010000

	errorFileNotFound = syscall.Errno(2)
)

// ------------------------------------------------------------------ Registry paths ------------------------------------------------------------------

// splitRegistryPath recognizes a registry path and returns the root key, the sub key and the registry view flag.
func splitRegistryPath(path string) (root syscall.Handle, subKey string, view uint32, ok bool) {
	rootName, subKey, _ := strings.Cut(path, `\`)
	subKey = strings.Trim(subKey, `\`)
	rootName = strings.ToUpper(strings.TrimSpace(rootName))
	switch {
	case strings.HasSuffix(rootName, "64"):
		view, rootName = keyWow64_64, strings.TrimSuffix(rootName, "64")
	case strings.HasSuffix(rootName, "32"):
		view, rootName = keyWow64_32, strings.TrimSuffix(rootName, "32")
	}
	switch rootName {
	case "HKEY_CLASSES_ROOT", "HKCR":
		root = syscall.HKEY_CLASSES_ROOT
	case "HKEY_CURRENT_USER", "HKEY_CURENT_USER", "HKCU": // HKEY_CURENT_USER: spelling used in the AutoHotkey version
		root = syscall.HKEY_CURRENT_USER
	case "HKEY_LOCAL_MACHINE", "HKLM":
		root = syscall.HKEY_LOCAL_MACHINE
	case "HKEY_USERS", "HKU":
		root = syscall.HKEY_USERS
	case "HKEY_CURRENT_CONFIG", "HKCC":
		root = syscall.HKEY_CURRENT_CONFIG
	default:
		return 0, "", 0, false
	}
	return root, subKey, view, true
}

// regKeyExists opens the key for reading. Without a 32/64 suffix the 64-bit helper sees the 64-bit registry view
// and the 32-bit helper the 32-bit view.
func regKeyExists(root syscall.Handle, subKey string, view uint32) bool {
	key, err := regOpen(root, subKey, keyQueryValue|view)
	if err != nil {
		return false
	}
	syscall.RegCloseKey(key)
	return true
}

func regOpen(root syscall.Handle, subKey string, access uint32) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(subKey)
	if err != nil {
		return 0, err
	}
	var key syscall.Handle
	err = syscall.RegOpenKeyEx(root, p, 0, access, &key)
	return key, err
}

// protectedRegistryKey: keys that RegDelete never deletes as a whole key (e.g. when a variable in the path is empty).
func protectedRegistryKey(root syscall.Handle, subKey string) bool {
	k := strings.ToLower(subKey)
	if k == "" {
		return true
	}
	if root == syscall.HKEY_USERS && !strings.Contains(k, `\`) {
		return true // a complete user hive
	}
	switch k {
	case "software", `software\microsoft`, `software\microsoft\windows`, `software\microsoft\windows\currentversion`,
		`software\classes`, `software\wow6432node`, `software\policies`, "system", `system\currentcontrolset`,
		"control panel", "environment", "sam", "security", "hardware":
		return true
	}
	return false
}

// ------------------------------------------------------------------ RegRead ------------------------------------------------------------------

// regRead: RegRead,<key>,<value name>[,<default>]. The result is stored in an environment variable named after the value.
func regRead(f []string) {
	keyName := transForm(field(f, 1))
	valueName := strings.TrimSpace(field(f, 2))
	def := transForm(field(f, 3))
	variable := strings.TrimSpace(field(f, 4))
	if variable == "" {
		variable = valueName
	}
	log(logInfo, "RegRead registry item '"+valueName+"' in '"+keyName+"' with default value '"+def+"'")

	value := def
	if v, err := regReadValue(keyName, valueName); err != nil {
		if err == errorFileNotFound {
			log(logInfo, "Registry key or value not found. The default value is used: "+def)
		} else {
			log(logWarn, "RegRead failed with Error: "+err.Error()+". The default value is used: "+def)
		}
	} else {
		value = v
		log(logInfo, "RegRead successfully executed with value: "+value)
	}
	setScriptVariable(variable, value)
}

// regReadValue returns the value as text, the same way AutoHotkey does: numbers in decimal,
// REG_BINARY as hexadecimal, REG_MULTI_SZ with a linefeed between the items, REG_EXPAND_SZ not expanded.
func regReadValue(keyName, valueName string) (string, error) {
	root, subKey, view, ok := splitRegistryPath(keyName)
	if !ok {
		return "", syscall.Errno(87) // ERROR_INVALID_PARAMETER
	}
	key, err := regOpen(root, subKey, keyQueryValue|view)
	if err != nil {
		return "", err
	}
	defer syscall.RegCloseKey(key)

	name, _ := syscall.UTF16PtrFromString(valueName)
	var valType uint32
	size := uint32(256)
	var buf []byte
	for {
		buf = make([]byte, size)
		err = syscall.RegQueryValueEx(key, name, nil, &valType, &buf[0], &size)
		if err != syscall.ERROR_MORE_DATA {
			break
		}
	}
	if err != nil {
		return "", err
	}
	buf = buf[:size]

	switch valType {
	case regSZ, regExpandSZ:
		return utf16BytesToString(buf), nil
	case regMultiSZ:
		items := strings.Split(strings.TrimRight(utf16BytesToRaw(buf), "\x00"), "\x00")
		return strings.Join(items, "\n"), nil
	case regDWORD:
		if len(buf) < 4 {
			return "0", nil
		}
		return strconv.FormatUint(uint64(binary.LittleEndian.Uint32(buf)), 10), nil
	case regQWORD:
		if len(buf) < 8 {
			return "0", nil
		}
		return strconv.FormatUint(binary.LittleEndian.Uint64(buf), 10), nil
	default: // REG_BINARY and other types
		return strings.ToUpper(hex.EncodeToString(buf)), nil
	}
}

func utf16BytesToRaw(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return string(utf16.Decode(u))
}

func utf16BytesToString(b []byte) string {
	s := utf16BytesToRaw(b)
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return s
}

// ------------------------------------------------------------------ RegWrite ------------------------------------------------------------------

// regWrite: RegWrite,<type>,<key>,<value name>,<value>. The key is created when it does not exist.
func regWrite(f []string) {
	valueType := strings.ToUpper(transForm(field(f, 1)))
	keyName := transForm(field(f, 2))
	valueName := transForm(field(f, 3))
	value := transForm(field(f, 4))
	log(logInfo, "RegWrite create '"+valueType+"' registry item '"+valueName+"' in '"+keyName+"' with value '"+value+"'")

	if err := regWriteValue(valueType, keyName, valueName, value); err != nil {
		log(logWarn, "RegWrite failed with Error: "+err.Error())
		return
	}
	log(logInfo, "RegWrite successfully executed.")
}

type textError string

func (e textError) Error() string { return string(e) }

func regWriteValue(valueType, keyName, valueName, value string) error {
	root, subKey, view, ok := splitRegistryPath(keyName)
	if !ok {
		return textError("'" + keyName + "' is not a valid registry key (use HKCR, HKCU, HKLM, HKU or HKCC)")
	}

	var data []byte
	var typ uint32
	switch valueType {
	case "REG_SZ", "REG_EXPAND_SZ":
		typ = regSZ
		if valueType == "REG_EXPAND_SZ" {
			typ = regExpandSZ
		}
		data = stringToUTF16Bytes(value + "\x00")
	case "REG_MULTI_SZ":
		typ = regMultiSZ
		data = stringToUTF16Bytes(strings.ReplaceAll(value, "\n", "\x00") + "\x00\x00")
	case "REG_DWORD":
		typ = regDWORD
		n, err := parseRegNumber(value, 32)
		if err != nil {
			return textError("'" + value + "' is not a valid REG_DWORD value")
		}
		data = binary.LittleEndian.AppendUint32(nil, uint32(n))
	case "REG_QWORD":
		typ = regQWORD
		n, err := parseRegNumber(value, 64)
		if err != nil {
			return textError("'" + value + "' is not a valid REG_QWORD value")
		}
		data = binary.LittleEndian.AppendUint64(nil, n)
	case "REG_BINARY":
		typ = regBinary
		b, err := hex.DecodeString(strings.ReplaceAll(value, " ", ""))
		if err != nil {
			return textError("'" + value + "' is not a valid REG_BINARY value (use hexadecimal, e.g. 01A2FF)")
		}
		data = b
	default:
		return textError("unknown value type '" + valueType + "' (use REG_SZ, REG_EXPAND_SZ, REG_MULTI_SZ, REG_DWORD, REG_QWORD or REG_BINARY)")
	}

	sub, _ := syscall.UTF16PtrFromString(subKey)
	var key syscall.Handle
	r, _, _ := procRegCreateKeyExW.Call(uintptr(root), uintptr(unsafe.Pointer(sub)), 0, 0, 0,
		uintptr(keySetValue|view), 0, uintptr(unsafe.Pointer(&key)), 0)
	if r != 0 {
		return syscall.Errno(r)
	}
	defer syscall.RegCloseKey(key)

	name, _ := syscall.UTF16PtrFromString(valueName)
	var p uintptr
	if len(data) > 0 {
		p = uintptr(unsafe.Pointer(&data[0]))
	}
	r, _, _ = procRegSetValueExW.Call(uintptr(key), uintptr(unsafe.Pointer(name)), 0, uintptr(typ), p, uintptr(len(data)))
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

// parseRegNumber accepts decimal, hexadecimal (0x..) and negative numbers. An empty value is 0 (same as AutoHotkey).
func parseRegNumber(s string, bits int) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.ParseUint(s, 0, bits); err == nil {
		return n, nil
	}
	n, err := strconv.ParseInt(s, 0, bits)
	if bits == 32 {
		return uint64(uint32(n)), err
	}
	return uint64(n), err
}

func stringToUTF16Bytes(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[i*2:], c)
	}
	return b
}

// ------------------------------------------------------------------ RegDelete ------------------------------------------------------------------

// regDelete: RegDelete,<key>[,<value name>]. Without a value name the key and all its sub keys are deleted.
func regDelete(f []string) {
	keyName := transForm(field(f, 1))
	valueName := transForm(field(f, 2))
	root, subKey, view, ok := splitRegistryPath(keyName)

	if valueName != "" {
		log(logInfo, "RegDelete registry value '"+valueName+"' from '"+keyName+"'")
		if !ok {
			log(logWarn, "RegDelete failed: '"+keyName+"' is not a valid registry key.")
			return
		}
		key, err := regOpen(root, subKey, keySetValue|view)
		if err == nil {
			name, _ := syscall.UTF16PtrFromString(valueName)
			r, _, _ := procRegDeleteValueW.Call(uintptr(key), uintptr(unsafe.Pointer(name)))
			if r != 0 {
				err = syscall.Errno(r)
			}
			syscall.RegCloseKey(key)
		}
		logRegDeleteResult(err)
		return
	}

	log(logInfo, "RegDelete registry key: "+keyName)
	if !ok {
		log(logWarn, "RegDelete failed: '"+keyName+"' is not a valid registry key.")
		return
	}
	if protectedRegistryKey(root, subKey) {
		log(logError, "RegDelete refused for '"+keyName+"': a root or system key is never deleted.")
		return
	}
	logRegDeleteResult(regDeleteKey(root, subKey, view))
}

// regDeleteKey deletes the key with all sub keys and values in the selected registry view.
func regDeleteKey(root syscall.Handle, subKey string, view uint32) error {
	parent, leaf := "", subKey
	if i := strings.LastIndexByte(subKey, '\\'); i >= 0 {
		parent, leaf = subKey[:i], subKey[i+1:]
	}
	parentKey, err := regOpen(root, parent, keyQueryValue|keySetValue|keyEnumerateSubKey|accessDelete|view)
	if err != nil {
		return err
	}
	defer syscall.RegCloseKey(parentKey)
	if !regKeyExists(root, subKey, view) {
		return errorFileNotFound
	}

	name, _ := syscall.UTF16PtrFromString(leaf)
	r, _, _ := procRegDeleteTreeW.Call(uintptr(parentKey), uintptr(unsafe.Pointer(name)))
	if r != 0 && syscall.Errno(r) != errorFileNotFound {
		return syscall.Errno(r)
	}
	// RegDeleteTree normally removes the key itself as well; make sure the (now empty) key is gone.
	r, _, _ = procRegDeleteKeyExW.Call(uintptr(parentKey), uintptr(unsafe.Pointer(name)), uintptr(view), 0)
	if r != 0 && syscall.Errno(r) != errorFileNotFound {
		return syscall.Errno(r)
	}
	return nil
}

func logRegDeleteResult(err error) {
	switch {
	case err == nil:
		log(logInfo, "RegDelete successfully executed.")
	case err == errorFileNotFound:
		log(logWarn, "Registry key or value not found. Nothing to delete.")
	default:
		log(logWarn, "RegDelete failed with Error: "+err.Error())
	}
}

// ------------------------------------------------------------------ INI files ------------------------------------------------------------------

// iniNotFound is used as default value to detect that a key does not exist.
const iniNotFound = "\x01MSIXHelper-not-found\x01"

// iniReadAction: IniRead,<file>,<section>,<key>[,<default>]. The result is stored in an environment variable named after the key.
func iniReadAction(f []string) {
	file := localPath(transForm(field(f, 1)))
	section := strings.TrimSpace(field(f, 2))
	keyName := strings.TrimSpace(field(f, 3))
	def := transForm(field(f, 4))
	variable := strings.TrimSpace(field(f, 5))
	if variable == "" {
		variable = keyName
	}
	log(logInfo, "IniRead from file name '"+file+"' using section name '"+section+"' for key name '"+keyName+"' with default value '"+def+"'")

	value := def
	switch {
	case !pathExists(file) || isDir(file):
		log(logWarn, "IniRead failed: '"+file+"' not found. The default value is used: "+def)
	default:
		if v := iniRead(file, section, keyName, iniNotFound); v == iniNotFound {
			log(logInfo, "Key name not found. The default value is used: "+def)
		} else {
			value = v
			log(logInfo, "IniRead successfully executed with value: "+value)
		}
	}
	setScriptVariable(variable, value)
}

// iniWriteAction: IniWrite,<value>,<file>,<section>,<key>. A new file is created as UTF-16 LE (same as AutoHotkey),
// so values with special characters are stored correctly. The folder must exist.
func iniWriteAction(f []string) {
	value := transForm(field(f, 1))
	file := localPath(transForm(field(f, 2)))
	section := strings.TrimSpace(field(f, 3))
	keyName := strings.TrimSpace(field(f, 4))
	log(logInfo, "IniWrite value '"+value+"' in file name '"+file+"' for section name '"+section+"' with key name '"+keyName+"'")

	if section == "" || keyName == "" {
		log(logWarn, "IniWrite failed: section name and key name are required.")
		return
	}
	if !pathExists(file) {
		if err := os.WriteFile(file, []byte{0xFF, 0xFE}, 0o644); err != nil {
			log(logWarn, "IniWrite failed with Error: "+err.Error())
			return
		}
	}
	if err := writeProfileString(file, section, keyName, value, true, true); err != nil {
		log(logWarn, "IniWrite failed with Error: "+err.Error())
		return
	}
	log(logInfo, "IniWrite successfully executed.")
}

// iniDeleteAction: IniDelete,<file>,<section>[,<key>]. Without a key the whole section is deleted.
func iniDeleteAction(f []string) {
	file := localPath(transForm(field(f, 1)))
	section := strings.TrimSpace(field(f, 2))
	keyName := strings.TrimSpace(field(f, 3))
	if keyName == "" {
		log(logInfo, "IniDelete section '"+section+"' (all keys) from file name '"+file+"'")
	} else {
		log(logInfo, "IniDelete key name '"+keyName+"' in section '"+section+"' from file name '"+file+"'")
	}

	if !pathExists(file) || isDir(file) {
		log(logWarn, "'"+file+"' not found. Nothing to delete.")
		return
	}
	if section == "" {
		log(logWarn, "IniDelete failed: a section name is required.")
		return
	}
	if err := writeProfileString(file, section, keyName, "", keyName != "", false); err != nil {
		log(logWarn, "IniDelete failed with Error: "+err.Error())
		return
	}
	log(logInfo, "IniDelete successfully executed.")
}

// writeProfileString calls WritePrivateProfileStringW. A missing key or value is passed as NULL:
// key NULL deletes the section, value NULL deletes the key.
func writeProfileString(file, section, keyName, value string, withKey, withValue bool) error {
	f, _ := syscall.UTF16PtrFromString(file)
	s, _ := syscall.UTF16PtrFromString(section)
	var k, v *uint16
	if withKey {
		k, _ = syscall.UTF16PtrFromString(keyName)
	}
	if withValue {
		v, _ = syscall.UTF16PtrFromString(value)
	}
	r, _, err := procWritePrivateProfileStringW.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(k)),
		uintptr(unsafe.Pointer(v)), uintptr(unsafe.Pointer(f)))
	if r == 0 {
		return err
	}
	return nil
}

// setScriptVariable stores the result of RegRead or IniRead in a session environment variable.
func setScriptVariable(name, value string) {
	if err := os.Setenv(name, value); err != nil {
		log(logWarn, "Session environment variable failed to set for '"+name+"' with value '"+value+"' Error: "+err.Error())
		return
	}
	log(logInfo, "Session environment variable successfully set for '"+name+"' with value: "+value)
}
