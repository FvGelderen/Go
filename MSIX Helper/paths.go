//go:build windows

// paths.go - relative paths and links (version 0.15).
//
// Relative paths in the INI file are relative to the folder of the MSIX Helper exe (helperDir):
//
//	FolderCopy,Test.zip,%LOCALAPPDATA%\MyApp      -> <helper folder>\Test.zip
//	FileCopy,Defaults\settings.ini,%APPDATA%\MyApp\ -> <helper folder>\Defaults\settings.ini
//	Run,Tools\setup.exe /S                         -> "<helper folder>\Tools\setup.exe" /S
//
// Not changed: absolute paths (C:\..., \\server\share), links (https://, mailto:, ms-settings:, ...),
// registry keys (IfExist) and values that still contain an unknown %VARIABLE%.
// A program name without folder (notepad.exe, cmd.exe, ping) is taken from the helper folder when it
// exists there, otherwise it is left to the Windows search path (System32, PATH, ...).
package main

import (
	"path/filepath"
	"strings"
)

// helperDir is the folder of this executable (set in main).
var helperDir string

// isURL is true for a link with a protocol (scheme) of at least 2 characters followed by a colon:
// https://..., http://..., mailto:..., ms-settings:..., ftp://... A drive letter (C:) is never a link.
func isURL(s string) bool {
	i := strings.IndexByte(s, ':')
	if i < 2 {
		return false
	}
	for k := 0; k < i; k++ {
		c := s[k]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case k > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// localPath makes a relative file or folder path absolute, based on the folder of this executable.
// Wildcards are kept, and so is a trailing backslash (FileCopy uses it to recognise a destination folder).
func localPath(p string) string {
	if p == "" || helperDir == "" || isAbsolute(p) || isURL(p) || strings.Contains(p, "%") {
		return p
	}
	return cleanPath(helperDir + `\` + strings.TrimLeft(p, `\/`))
}

// cleanPath removes .\ and ..\ parts and double backslashes, and keeps a trailing backslash.
func cleanPath(p string) string {
	trailing := strings.HasSuffix(p, `\`) || strings.HasSuffix(p, "/")
	p = filepath.Clean(p)
	if trailing && !strings.HasSuffix(p, `\`) {
		p += `\`
	}
	return p
}

// programPath resolves a program (or document) that may also be found through the Windows search path:
//   - absolute paths and links are not changed
//   - a relative path that exists in the helper folder is used from there
//   - a name without folder that is not in the helper folder is left as is (notepad.exe, cmd.exe, ...)
//   - any other relative path is made absolute, so the log shows where it was looked for
func programPath(p string) string {
	if p == "" || isAbsolute(p) || isURL(p) {
		return p
	}
	if full := localPath(p); fileExists(full) {
		return full
	}
	if !strings.ContainsAny(p, `\/`) {
		return p
	}
	return localPath(p)
}

// commandPath resolves the program of a command line: "<program>" <arguments> or <program> <arguments>.
func commandPath(cmd string) string {
	if cmd == "" || isURL(cmd) || isAbsolute(cmd) {
		return cmd
	}
	if strings.HasPrefix(cmd, `"`) {
		if end := strings.IndexByte(cmd[1:], '"'); end >= 0 {
			return `"` + programPath(cmd[1:1+end]) + `"` + cmd[end+2:]
		}
		return cmd
	}
	// Unquoted: the whole value can be one relative file with spaces (My Tools\setup.exe).
	if full := localPath(cmd); fileExists(full) {
		return quoteIfNeeded(full)
	}
	prog, rest, found := strings.Cut(cmd, " ")
	if found {
		rest = " " + rest
	}
	return quoteIfNeeded(programPath(prog)) + rest
}

// splitCommand splits a command line into the file and its parameters (for ShellExecute).
func splitCommand(cmd string) (file, params string) {
	if strings.HasPrefix(cmd, `"`) {
		if end := strings.IndexByte(cmd[1:], '"'); end >= 0 {
			return cmd[1 : 1+end], strings.TrimSpace(cmd[end+2:])
		}
	}
	if isURL(cmd) || pathExists(cmd) {
		return cmd, ""
	}
	if f, p, ok := strings.Cut(cmd, " "); ok {
		return f, strings.TrimSpace(p)
	}
	return cmd, ""
}

// joinParams joins arguments into one parameter string (quoted when they contain a space).
func joinParams(params []string) string {
	list := make([]string, len(params))
	for i, p := range params {
		list[i] = quoteIfNeeded(p)
	}
	return strings.Join(list, " ")
}
