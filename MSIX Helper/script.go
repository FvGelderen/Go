//go:build windows

// script.go - PreLaunch and PostExit script engine (port of the Script() function of the AutoHotkey version).
//
// A script section is a list of actions, one per line, with comma separated parameters:
//
//	[MyPreLaunch]
//	FolderCreate,%LOCALAPPDATA%\MyApp
//	IfNotExist,%LOCALAPPDATA%\MyApp\settings.ini,CopyDefaults
//	EnvSet,MyVariable,Hello
//
// Rules (same as the AutoHotkey version):
//   - The section ends at the first non-empty line without a comma (normally the next [section]).
//   - Parameters cannot contain a comma. Values are trimmed; %VARIABLES% and `x escapes are translated.
//   - Every section can be executed only once per PreLaunch or PostExit run (protects against If/Else loops).
//
// Supported in this version: IfEqual, IfNotEqual, IfExist, IfNotExist,
// FolderCreate, FileCopy, FolderCopy, FileDelete, FolderDelete, EnvSet,
// RegRead, RegWrite, RegDelete, IniRead, IniWrite and IniDelete (see regini.go),
// Run, FileAppend, StringReplace, FileCreateShortcut and Download (see actions.go)
// and Powershell (see powershell.go).
//
// Relative file and folder paths are relative to the folder of the MSIX Helper exe (see paths.go).
//
// Log levels: WARN when an action fails or has nothing to do (the app still starts),
// ERROR only for critical problems (no INI file, a safety block on a delete action).
package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"
)

var (
	procCopyFileW           = kernel32.NewProc("CopyFileW")
	procMultiByteToWideChar = kernel32.NewProc("MultiByteToWideChar")
)

// notPortedYet are actions of the AutoHotkey version that are not available in the Go version yet.
var notPortedYet = map[string]bool{}

// scriptRunner executes the script sections of one PreLaunch or PostExit run.
type scriptRunner struct {
	iniFile  string
	lines    []string        // all lines of the INI file
	executed map[string]bool // sections already executed in this run (lower case)
}

// newScriptRunner reads the INI file as text. A new runner is created for each PreLaunch and PostExit run,
// so the INI file is read again (changes made during PreLaunch are visible in PostExit).
func newScriptRunner(iniFile string) *scriptRunner {
	return &scriptRunner{iniFile: iniFile, lines: readLines(iniFile), executed: map[string]bool{}}
}

// run executes one script section and returns the number of executed actions.
func (r *scriptRunner) run(section string) int {
	section = strings.TrimSpace(section)
	if section == "" {
		return 0
	}
	if r.lines == nil {
		log(logError, "Configuration file not found: "+r.iniFile)
		return 0
	}
	key := strings.ToLower(section)
	if r.executed[key] {
		log(logWarn, "Script section "+section+" is already executed. Each section can be executed only once for each PreLaunch and PostExit script section. Please check the if/else statements.")
		return 0
	}
	r.executed[key] = true

	count := 0
	for _, item := range r.sectionItems(section) {
		r.execute(item)
		count++
	}
	return count
}

// sectionItems returns the action lines of a section.
func (r *scriptRunner) sectionItems(section string) []string {
	header := "[" + section + "]"
	var items []string
	found := false
	for _, line := range r.lines {
		line = strings.TrimSpace(line)
		if !found {
			found = strings.EqualFold(line, header)
			continue
		}
		if line == "" || strings.HasPrefix(line, ";") {
			continue // empty lines and comments are skipped
		}
		if !strings.Contains(line, ",") {
			break // end of the section
		}
		items = append(items, line)
	}
	if !found {
		log(logWarn, "Script section ["+section+"] not found in the INI file.")
	}
	return items
}

// execute runs one action line.
func (r *scriptRunner) execute(line string) {
	f := strings.Split(line, ",")
	name := strings.TrimSpace(f[0])
	switch strings.ToLower(name) {
	case "ifequal", "ifnotequal":
		r.ifEqual(name, f)
	case "ifexist", "ifnotexist":
		r.ifExist(name, f)
	case "foldercreate":
		folderCreate(f)
	case "filecopy":
		fileCopy(f)
	case "foldercopy":
		folderCopy(f)
	case "filedelete":
		fileDelete(f)
	case "folderdelete":
		folderDelete(f)
	case "envset":
		envSet(f)
	case "regread":
		regRead(f)
	case "regwrite":
		regWrite(f)
	case "regdelete":
		regDelete(f)
	case "iniread":
		iniReadAction(f)
	case "iniwrite":
		iniWriteAction(f)
	case "inidelete":
		iniDeleteAction(f)
	case "run":
		runAction(f)
	case "fileappend":
		fileAppendAction(f)
	case "stringreplace":
		stringReplaceAction(f)
	case "filecreateshortcut":
		fileCreateShortcutAction(f)
	case "download":
		downloadAction(f)
	case "powershell":
		powershellAction(f)
	default:
		if notPortedYet[strings.ToLower(name)] {
			log(logWarn, "Script action '"+name+"' is not supported yet in the Go version and is skipped.")
		} else {
			log(logWarn, "Unknown script action '"+name+"' is skipped.")
		}
	}
}

// field returns parameter i of an action line, or "" when it is missing.
func field(f []string, i int) string {
	if i < len(f) {
		return f[i]
	}
	return ""
}

// ------------------------------------------------------------------ If statements ------------------------------------------------------------------

// ifEqual: IfEqual,<variable>,<value>,<if section>[,<else section>] (IfNotEqual works the same, inverted).
func (r *scriptRunner) ifEqual(name string, f []string) {
	variable := strings.TrimSpace(field(f, 1))
	value := strings.TrimSpace(field(f, 2))
	ifSection := strings.TrimSpace(field(f, 3))
	elseSection := strings.TrimSpace(field(f, 4))
	logIf(name, "variable name '"+variable+"' with value '"+value+"'", ifSection, elseSection)

	actual := os.Getenv(variable)
	condition := valuesEqual(value, actual)
	if strings.EqualFold(name, "IfNotEqual") {
		condition = !condition
	}
	r.branch(name, "variable '"+variable+"' has value '"+actual+"'", condition, ifSection, elseSection)
}

// ifExist: IfExist,<file, folder or registry key>,<if section>[,<else section>] (IfNotExist works the same, inverted).
// Files and folders may contain wildcards. Registry keys start with HKCR, HKCU, HKLM, HKU or HKCC (short or long name).
func (r *scriptRunner) ifExist(name string, f []string) {
	path := transForm(field(f, 1))
	ifSection := strings.TrimSpace(field(f, 2))
	elseSection := strings.TrimSpace(field(f, 3))
	root, subKey, view, isKey := splitRegistryPath(path)
	if !isKey {
		path = localPath(path)
	}
	logIf(name, "file, folder (path) or registry key name '"+path+"'", ifSection, elseSection)

	var exists bool
	if isKey {
		exists = regKeyExists(root, subKey, view)
	} else {
		exists = pathExists(path)
	}
	reason := "'" + path + "' does not exist"
	if exists {
		reason = "'" + path + "' exists"
	}
	condition := exists
	if strings.EqualFold(name, "IfNotExist") {
		condition = !condition
	}
	r.branch(name, reason, condition, ifSection, elseSection)
}

func logIf(name, subject, ifSection, elseSection string) {
	if elseSection != "" {
		log(logInfo, "Using "+name+" statement for "+subject+". When true, goto script section '"+ifSection+"'. Else goto script section '"+elseSection+"'.")
	} else {
		log(logInfo, "Using "+name+" statement for "+subject+". When true, goto script section '"+ifSection+"'. Else, continue...")
	}
}

// branch logs the result of the if statement and executes the if section when the condition is true,
// otherwise the else section (when given).
func (r *scriptRunner) branch(name, reason string, condition bool, ifSection, elseSection string) {
	next := elseSection
	result := "False"
	if condition {
		next = ifSection
		result = "True"
	}
	if next == "" {
		log(logInfo, name+" result: "+result+" ("+reason+"). Continue...")
		return
	}
	log(logInfo, name+" result: "+result+" ("+reason+"). Goto script section '"+next+"'.")
	log(logInfo, "[ Performing script section: "+next+" ]")
	r.run(next)
}

// valuesEqual compares like the = operator in AutoHotkey: numerically when both are numbers, otherwise case-insensitive.
func valuesEqual(a, b string) bool {
	if fa, errA := strconv.ParseFloat(strings.TrimSpace(a), 64); errA == nil {
		if fb, errB := strconv.ParseFloat(strings.TrimSpace(b), 64); errB == nil {
			return fa == fb
		}
	}
	return strings.EqualFold(a, b)
}

// ------------------------------------------------------------------ File and folder actions ------------------------------------------------------------------

// folderCreate: FolderCreate,<folder> (parent folders are created too).
func folderCreate(f []string) {
	dest := localPath(transForm(field(f, 1)))
	log(logInfo, "FolderCreate: "+dest)
	if pathExists(dest) {
		log(logInfo, "'"+dest+"' already exists.")
		return
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		log(logWarn, "FolderCreate failed with Error: "+err.Error())
		return
	}
	log(logInfo, "FolderCreate successfully executed.")
}

// fileCopy: FileCopy,<source file or pattern>,<destination file, pattern or folder>[,<overwrite 1/0>]
func fileCopy(f []string) {
	source := localPath(transForm(field(f, 1)))
	dest := localPath(transForm(field(f, 2)))
	overwrite := transForm(field(f, 3)) == "1"
	log(logInfo, "FileCopy from source '"+source+"' to destination '"+dest+"' (OverWrite="+boolToStr(overwrite)+")")
	if !pathExists(source) {
		log(logWarn, "'"+source+"' not found. Nothing to copy.")
		return
	}
	files := []string{source}
	if hasWildcard(source) {
		files = findFiles(source, false)
	} else if isDir(source) {
		log(logWarn, "'"+source+"' is a folder. Use FolderCopy to copy a folder.")
		return
	}
	failed := 0
	for _, src := range files {
		dst := copyDestination(src, dest)
		if err := copyFile(src, dst, overwrite); err != nil {
			failed++
			log(logWarn, "FileCopy failed for '"+src+"' to '"+dst+"' with Error: "+err.Error())
		}
	}
	if failed > 0 {
		log(logWarn, "FileCopy failed for "+strconv.Itoa(failed)+" of "+strconv.Itoa(len(files))+" file(s).")
	} else {
		log(logInfo, "FileCopy successfully executed ("+strconv.Itoa(len(files))+" file(s)).")
	}
}

// folderCopy: FolderCopy,<source folder or .zip file>,<destination folder>[,<overwrite 1/0>]
// The contents of the source folder (including sub folders) are copied into the destination folder.
// When the source is a .zip file, its contents are extracted into the destination folder (see zip.go).
func folderCopy(f []string) {
	source := strings.TrimRight(localPath(transForm(field(f, 1))), `\/`)
	dest := strings.TrimRight(localPath(transForm(field(f, 2))), `\/`)
	overwrite := transForm(field(f, 3)) == "1"
	log(logInfo, "FolderCopy from source '"+source+"' to destination '"+dest+"' (OverWrite="+boolToStr(overwrite)+")")
	if !isDir(source) {
		if pathExists(source) && !hasWildcard(source) {
			folderCopyZip(source, dest, overwrite)
		} else {
			log(logWarn, "'"+source+"' not found. Nothing to copy.")
		}
		return
	}
	if !overwrite && pathExists(dest) {
		log(logInfo, "'"+dest+"' already exists. Nothing is copied because OverWrite=0.")
		return
	}
	if failed := copyDir(source, dest, overwrite); failed > 0 {
		log(logWarn, "FolderCopy failed for "+strconv.Itoa(failed)+" files or folders.")
	} else {
		log(logInfo, "FolderCopy successfully executed.")
	}
}

// fileDelete: FileDelete,<file or pattern>
func fileDelete(f []string) {
	pattern := localPath(transForm(field(f, 1)))
	log(logInfo, "FileDelete: "+pattern)
	if !pathExists(pattern) {
		log(logWarn, "'"+pattern+"' not found. Nothing to delete.")
		return
	}
	files := []string{pattern}
	if hasWildcard(pattern) {
		files = findFiles(pattern, false)
	} else if isDir(pattern) {
		log(logWarn, "'"+pattern+"' is a folder. Use FolderDelete to delete a folder.")
		return
	}
	failed := 0
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			failed++
			log(logWarn, "FileDelete failed for '"+file+"' with Error: "+err.Error())
		}
	}
	if failed == 0 {
		log(logInfo, "FileDelete successfully executed ("+strconv.Itoa(len(files))+" file(s)).")
	}
}

// folderDelete: FolderDelete,<folder> (the folder is deleted with all its contents).
func folderDelete(f []string) {
	dir := strings.TrimRight(localPath(transForm(field(f, 1))), `\/`)
	log(logInfo, "FolderDelete: "+dir)
	if !isDir(dir) {
		log(logWarn, "'"+dir+"' not found. Nothing to delete.")
		return
	}
	// Safety net: never delete a drive root (e.g. when a variable in the path is empty).
	if isTopLevelPath(dir) {
		log(logError, "FolderDelete refused for '"+dir+"': a drive root or top level path is never deleted.")
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		// Newer Go versions refuse to enter a folder that is a link or reparse point ("too many levels of
		// symbolic links"). That happens with redirected profile folders (VDI, FSLogix) and some MSIX
		// AppData folders. Fall back to a plain delete that removes nested links without following them.
		log(logInfo, "FolderDelete: the standard delete failed ("+err.Error()+"). Trying again with a step-by-step delete.")
		if err := removeTree(dir); err != nil {
			log(logWarn, "FolderDelete failed with Error: "+err.Error())
			return
		}
	}
	log(logInfo, "FolderDelete successfully executed.")
}

// removeTree deletes a folder with all its contents. The folder itself may be a link (it is opened like
// a normal folder); links INSIDE it are removed as links, their targets are never touched.
// Read-only files are made writable before they are deleted.
func removeTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := dir + `\` + e.Name()
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
			if err := removeTree(p); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(p); err != nil {
			os.Chmod(p, 0666) // clear the read-only attribute and try once more
			if err := os.Remove(p); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(dir); err != nil {
		os.Chmod(dir, 0777)
		return os.Remove(dir)
	}
	return nil
}

// envSet: EnvSet,<name>,<value>
func envSet(f []string) {
	name := strings.TrimSpace(field(f, 1))
	value := transForm(field(f, 2))
	log(logInfo, "EnvSet setting session environment variable name '"+name+"' with value '"+value+"'")
	if err := os.Setenv(name, value); err != nil {
		log(logWarn, "Session environment variable failed to set for '"+name+"' with value '"+value+"' Error: "+err.Error())
		return
	}
	log(logInfo, "Session environment variable successfully set for '"+name+"' with value: "+value)
}

// ------------------------------------------------------------------ File helpers ------------------------------------------------------------------

func hasWildcard(p string) bool { return strings.ContainsAny(p, "*?") }

// isTopLevelPath is true for a drive root (C:\) or a network share root (\\server\share).
func isTopLevelPath(p string) bool {
	p = strings.TrimRight(p, `\/`)
	if strings.HasPrefix(p, `\\`) {
		return strings.Count(strings.TrimPrefix(p, `\\`), `\`) < 2
	}
	return len(p) <= 2 || !strings.Contains(p, `\`)
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// pathExists works like FileExist in AutoHotkey: files and folders, wildcards allowed.
func pathExists(p string) bool {
	if p == "" {
		return false
	}
	if hasWildcard(p) {
		return len(findFiles(p, true)) > 0
	}
	_, err := os.Stat(p)
	return err == nil
}

// findFiles returns the full paths that match a wildcard pattern (FindFirstFile / FindNextFile).
func findFiles(pattern string, includeDirs bool) []string {
	p, err := syscall.UTF16PtrFromString(pattern)
	if err != nil {
		return nil
	}
	var data syscall.Win32finddata
	h, err := syscall.FindFirstFile(p, &data)
	if err != nil {
		return nil
	}
	defer syscall.FindClose(h)
	dir := parentDir(pattern)
	var list []string
	for {
		name := syscall.UTF16ToString(data.FileName[:])
		isFolder := data.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0
		if name != "." && name != ".." && (includeDirs || !isFolder) {
			if dir != "" {
				list = append(list, dir+`\`+name)
			} else {
				list = append(list, name)
			}
		}
		if syscall.FindNextFile(h, &data) != nil {
			break
		}
	}
	return list
}

// copyDestination works out the destination file name, like FileCopy in AutoHotkey:
//   - an existing folder or a path ending with \ : the file keeps its name
//   - *.*  keeps the name, *.ext changes the extension, name.* changes the name and keeps the extension
//   - anything else is the new file name
func copyDestination(src, dest string) string {
	name := src[strings.LastIndexAny(src, `\/`)+1:]
	if strings.HasSuffix(dest, `\`) || strings.HasSuffix(dest, "/") || isDir(dest) {
		return strings.TrimRight(dest, `\/`) + `\` + name
	}
	destName := dest[strings.LastIndexAny(dest, `\/`)+1:]
	if !strings.Contains(destName, "*") {
		return dest
	}
	base, ext := splitExt(name)
	patternBase, patternExt := splitExt(destName)
	if patternBase != "*" {
		base = patternBase
	}
	if patternExt != ".*" && !(patternBase == "*" && patternExt == "") {
		ext = patternExt
	}
	if dir := parentDir(dest); dir != "" {
		return dir + `\` + base + ext
	}
	return base + ext
}

// splitExt splits "name.ext" into "name" and ".ext".
func splitExt(name string) (string, string) {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[:i], name[i:]
	}
	return name, ""
}

// copyFile copies one file with CopyFileW (keeps attributes and timestamps, like AutoHotkey).
func copyFile(src, dst string, overwrite bool) error {
	s, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	d, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	failIfExists := uintptr(1)
	if overwrite {
		failIfExists = 0
	}
	if r, _, callErr := procCopyFileW.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(d)), failIfExists); r == 0 {
		return callErr
	}
	return nil
}

// copyDir copies a folder recursively and returns the number of failures.
func copyDir(src, dst string, overwrite bool) int {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		log(logWarn, "FolderCopy could not create '"+dst+"' with Error: "+err.Error())
		return 1
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		log(logWarn, "FolderCopy could not read '"+src+"' with Error: "+err.Error())
		return 1
	}
	failed := 0
	for _, e := range entries {
		s := src + `\` + e.Name()
		d := dst + `\` + e.Name()
		if e.IsDir() {
			failed += copyDir(s, d, overwrite)
			continue
		}
		if err := copyFile(s, d, overwrite); err != nil {
			failed++
			log(logWarn, "FolderCopy failed for '"+s+"' with Error: "+err.Error())
		}
	}
	return failed
}

// ------------------------------------------------------------------ Text helpers ------------------------------------------------------------------

// transForm is the port of the AutoHotkey TransForm function:
//   - trims the value
//   - %NAME% is replaced by the environment variable; unknown or empty variables stay as they are
//   - `x becomes x (e.g. `% for a literal percent sign)
func transForm(s string) string {
	s = strings.TrimSpace(s)
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' {
			if j := strings.IndexByte(s[i+1:], '%'); j >= 0 {
				name := s[i+1 : i+1+j]
				if v := os.Getenv(name); name != "" && v != "" {
					out.WriteString(v)
				} else {
					out.WriteString(s[i : i+j+2])
				}
				i += j + 1
				continue
			}
		} else if c == '`' && i+1 < len(s) {
			_, size := utf8.DecodeRuneInString(s[i+1:])
			out.WriteString(s[i+1 : i+1+size])
			i += size
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

// readLines reads a text file like FileRead in AutoHotkey: UTF-16 LE (BOM), UTF-8 (with or without BOM) or ANSI.
func readLines(file string) []string {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	text, _ := decodeText(data)
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

