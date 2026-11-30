//go:build windows

// zip.go - FolderCopy from a .zip file (same as DirCopy in AutoHotkey v2, which extracts a zip file as source).
//
//	FolderCopy,<file.zip>,<destination folder>[,<overwrite 1/0>]
//
// The contents of the zip file (including sub folders) are extracted into the destination folder.
// Only the Go standard library is used (archive/zip): Store and Deflate compression, zip64 supported.
// Not supported: password protected (encrypted) zip files and other compression methods (e.g. LZMA, BZIP2).
// File names without the UTF-8 flag (zip files made by Windows Explorer) are read with the OEM code page.
// Entries that point outside the destination folder (..\ or absolute paths) are skipped for safety (zip slip).
package main

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const cpOEM = 1 // CP_OEMCP

// unzipTo extracts zipFile into dest and returns the number of files, folders and failures.
// A zip that cannot be opened returns ok=false.
func unzipTo(zipFile, dest string, overwrite bool) (files, folders, failed int, ok bool) {
	r, err := zip.OpenReader(zipFile)
	if err != nil {
		log(logWarn, "'"+zipFile+"' is not a folder or a valid .zip file ("+err.Error()+").")
		return 0, 0, 0, false
	}
	defer r.Close()

	if err := os.MkdirAll(dest, 0o755); err != nil {
		log(logWarn, "FolderCopy could not create '"+dest+"' with Error: "+err.Error())
		return 0, 0, 1, true
	}
	destAbs, _ := filepath.Abs(dest)
	destAbs = strings.TrimRight(destAbs, `\`) + `\`

	for _, f := range r.File {
		name := f.Name
		if f.NonUTF8 {
			name = codePageToString([]byte(f.Name), cpOEM)
		}
		name = strings.ReplaceAll(name, "/", `\`)
		isFolder := strings.HasSuffix(name, `\`) || f.FileInfo().IsDir()
		name = strings.Trim(name, `\`)
		if name == "" {
			continue
		}
		target := filepath.Join(dest, name)
		targetAbs, _ := filepath.Abs(target)
		if filepath.IsAbs(name) || strings.Contains(name, ":") || !strings.HasPrefix(strings.ToLower(targetAbs+`\`), strings.ToLower(destAbs)) {
			failed++
			log(logWarn, "FolderCopy skipped '"+name+"' because it points outside the destination folder.")
			continue
		}
		if isFolder {
			if err := os.MkdirAll(target, 0o755); err != nil {
				failed++
				log(logWarn, "FolderCopy could not create '"+target+"' with Error: "+err.Error())
			} else {
				folders++
			}
			continue
		}
		if err := extractFile(f, target, overwrite); err != nil {
			failed++
			log(logWarn, "FolderCopy failed for '"+name+"' with Error: "+err.Error())
		} else {
			files++
		}
	}
	return files, folders, failed, true
}

func extractFile(f *zip.File, target string, overwrite bool) error {
	if _, err := os.Stat(target); err == nil && !overwrite {
		return os.ErrExist
	}
	if f.Flags&0x1 != 0 {
		return errString("the file is password protected (encrypted)")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	// Write to a temporary file first, so a broken zip never leaves a half written file behind.
	tmp := target + ".msixhelper.tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, rc)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if overwrite {
		os.Chmod(target, 0o666) // clear read-only, otherwise the rename fails
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	if !f.Modified.IsZero() {
		os.Chtimes(target, f.Modified, f.Modified)
	}
	if f.Mode()&0o200 == 0 {
		os.Chmod(target, 0o444) // keep the read-only attribute of the zip entry
	}
	return nil
}

type errString string

func (e errString) Error() string { return string(e) }

// folderCopyZip is called by folderCopy when the source is a file.
func folderCopyZip(source, dest string, overwrite bool) {
	if !overwrite && pathExists(dest) {
		log(logInfo, "'"+dest+"' already exists. Nothing is extracted because OverWrite=0.")
		return
	}
	files, folders, failed, ok := unzipTo(source, dest, overwrite)
	if !ok {
		return
	}
	counts := strconv.Itoa(files) + " file(s), " + strconv.Itoa(folders) + " folder(s)"
	if failed > 0 {
		log(logWarn, "FolderCopy from .zip failed for "+strconv.Itoa(failed)+" item(s) ("+counts+" extracted).")
	} else {
		log(logInfo, "FolderCopy from .zip successfully executed ("+counts+" extracted).")
	}
}
