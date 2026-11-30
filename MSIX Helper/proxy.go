//go:build windows

// proxy.go - proxy information and diagnostics for the Download action (version 0.15.2, refined in 0.15.3 to 0.15.5).
//
// Download uses URLDownloadToFileW (urlmon/WinINet), which follows the proxy settings of
// Internet Options for the current user (manual proxy, automatic configuration script and
// automatic detection), also when they are set by Group Policy. This file only adds logging:
//
//   - Before the download: the proxy settings of the user are logged when a proxy is configured.
//   - After a failed download: the proxy for this URL is determined (also from a PAC script or
//     automatic detection) and the URL is requested once more with WinINet, without any prompt,
//     to log the HTTP status code (for example 407 = the proxy asks for a user name and password).
//
// No user name or password is ever asked for or stored.
package main

import (
	"net/url"
	"path"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var (
	winhttp                                   = syscall.NewLazyDLL("winhttp.dll")
	procWinHttpGetIEProxyConfigForCurrentUser = winhttp.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	procWinHttpOpen                           = winhttp.NewProc("WinHttpOpen")
	procWinHttpSetTimeouts                    = winhttp.NewProc("WinHttpSetTimeouts")
	procWinHttpGetProxyForUrl                 = winhttp.NewProc("WinHttpGetProxyForUrl")
	procWinHttpCloseHandle                    = winhttp.NewProc("WinHttpCloseHandle")
	procGlobalFree                            = kernel32.NewProc("GlobalFree")

	procInternetOpenW        = wininet.NewProc("InternetOpenW")
	procInternetOpenUrlW     = wininet.NewProc("InternetOpenUrlW")
	procInternetSetOptionW   = wininet.NewProc("InternetSetOptionW")
	procHttpQueryInfoW       = wininet.NewProc("HttpQueryInfoW")
	procInternetCloseHandle  = wininet.NewProc("InternetCloseHandle")
	procInternetQueryOptionW = wininet.NewProc("InternetQueryOptionW")

	proxyLogged bool // the proxy settings are logged once per run
)

const (
	proxyCheckTimeout = 10000 // milliseconds, for each step of the diagnostic request

	winhttpAutoproxyAutoDetect = 0x1
	winhttpAutoproxyConfigURL  = 0x2
	winhttpAutoDetectDHCP      = 0x1
	winhttpAutoDetectDNSA      = 0x2
	winhttpAccessNamedProxy    = 3

	internetOpenTypePreconfig = 0
	internetFlagReload        = 0x80000000
	internetFlagNoCacheWrite  = 0x04000000
	internetFlagNoCookies     = 0x00080000
	internetFlagNoUI          = 0x00000200
	internetOptionConnectTO   = 2
	internetOptionSendTO      = 5
	internetOptionReceiveTO   = 6
	internetOptionURL         = 34
	httpQueryStatusCode       = 19
	httpQueryFlagNumber       = 0x20000000
)

// WINHTTP_CURRENT_USER_IE_PROXY_CONFIG
type ieProxyConfig struct {
	AutoDetect    int32
	AutoConfigURL *uint16
	Proxy         *uint16
	ProxyBypass   *uint16
}

// WINHTTP_AUTOPROXY_OPTIONS
type autoProxyOptions struct {
	Flags           uint32
	AutoDetectFlags uint32
	AutoConfigURL   *uint16
	Reserved        uintptr
	Reserved2       uint32
	AutoLogon       int32
}

// WINHTTP_PROXY_INFO
type proxyInfo struct {
	AccessType  uint32
	Proxy       *uint16
	ProxyBypass *uint16
}

// proxySettings holds the Internet Options proxy settings of the current user.
type proxySettings struct {
	autoDetect bool
	script     string
	server     string
	bypass     string
}

func (s proxySettings) configured() bool {
	return s.autoDetect || s.script != "" || s.server != ""
}

// describe returns the settings as one line for the log.
func (s proxySettings) describe() string {
	var parts []string
	if s.autoDetect {
		parts = append(parts, "automatic detection")
	}
	if s.script != "" {
		parts = append(parts, "configuration script "+s.script)
	}
	if s.server != "" {
		p := "proxy server " + s.server
		if list := bypassList(s.bypass); len(list) > 0 {
			shown := list
			more := ""
			if len(list) > 5 {
				shown = list[:5]
				more = " and " + strconv.Itoa(len(list)-5) + " more"
			}
			p += " (bypass: " + strings.Join(shown, "; ") + more + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// bypassList splits the proxy bypass list of Internet Options (separated by ; or spaces).
func bypassList(bypass string) []string {
	var list []string
	for _, b := range strings.FieldsFunc(bypass, func(r rune) bool { return r == ';' || r == ' ' || r == '\t' }) {
		list = append(list, b)
	}
	return list
}

// bypassed reports whether the host of the URL is in the proxy bypass list.
// <local> matches host names without a dot; other entries may contain * and ? wildcards.
func bypassed(bypass, rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, b := range bypassList(strings.ToLower(bypass)) {
		if b == "<local>" {
			if !strings.Contains(host, ".") {
				return true
			}
			continue
		}
		b = strings.TrimPrefix(strings.TrimPrefix(b, "http://"), "https://")
		if ok, _ := path.Match(b, host); ok {
			return true
		}
		if ok, _ := path.Match(b, u.Host); ok { // entry with a port number
			return true
		}
	}
	return false
}

// wideString converts a NUL terminated UTF-16 string to a Go string.
func wideString(p *uint16) string {
	if p == nil {
		return ""
	}
	var s []uint16
	for ptr := unsafe.Pointer(p); ; ptr = unsafe.Add(ptr, 2) {
		c := *(*uint16)(ptr)
		if c == 0 {
			break
		}
		s = append(s, c)
	}
	return syscall.UTF16ToString(s)
}

// takeWide converts and frees a string that WinHTTP allocated with GlobalAlloc.
func takeWide(p *uint16) string {
	s := wideString(p)
	if p != nil {
		procGlobalFree.Call(uintptr(unsafe.Pointer(p)))
	}
	return s
}

// currentProxySettings reads the Internet Options proxy settings of the current user.
func currentProxySettings() (proxySettings, bool) {
	var cfg ieProxyConfig
	if r, _, _ := procWinHttpGetIEProxyConfigForCurrentUser.Call(uintptr(unsafe.Pointer(&cfg))); r == 0 {
		return proxySettings{}, false
	}
	return proxySettings{
		autoDetect: cfg.AutoDetect != 0,
		script:     takeWide(cfg.AutoConfigURL),
		server:     takeWide(cfg.Proxy),
		bypass:     takeWide(cfg.ProxyBypass),
	}, true
}

// logProxySettings is called before a download: it logs the proxy settings once per run.
// Only "automatic detection" is the Windows default and usually means: no proxy.
func logProxySettings() proxySettings {
	s, ok := currentProxySettings()
	if ok && s.configured() && !proxyLogged {
		proxyLogged = true
		if s.autoDetect && s.script == "" && s.server == "" {
			log(logInfo, "Proxy settings (Internet Options): automatic detection only (Windows default).")
		} else {
			log(logInfo, "Proxy settings (Internet Options): "+s.describe()+".")
		}
	}
	return s
}

// proxyForURL determines the proxy for this URL from the automatic configuration script or
// automatic detection. It returns "" when the URL is reached directly, or the Windows error code.
func proxyForURL(s proxySettings, url string) (string, uintptr) {
	agent, _ := syscall.UTF16PtrFromString(productName)
	h, _, err := procWinHttpOpen.Call(uintptr(unsafe.Pointer(agent)), 1, 0, 0, 0) // WINHTTP_ACCESS_TYPE_NO_PROXY
	if h == 0 {
		return "", errnoCode(err)
	}
	defer procWinHttpCloseHandle.Call(h)
	procWinHttpSetTimeouts.Call(h, proxyCheckTimeout, proxyCheckTimeout, proxyCheckTimeout, proxyCheckTimeout)

	opts := autoProxyOptions{AutoLogon: 1}
	if s.script != "" {
		opts.Flags |= winhttpAutoproxyConfigURL
		opts.AutoConfigURL, _ = syscall.UTF16PtrFromString(s.script)
	}
	if s.autoDetect {
		opts.Flags |= winhttpAutoproxyAutoDetect
		opts.AutoDetectFlags = winhttpAutoDetectDHCP | winhttpAutoDetectDNSA
	}
	pURL, _ := syscall.UTF16PtrFromString(url)
	var info proxyInfo
	r, _, err := procWinHttpGetProxyForUrl.Call(h, uintptr(unsafe.Pointer(pURL)), uintptr(unsafe.Pointer(&opts)), uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return "", errnoCode(err)
	}
	proxy := takeWide(info.Proxy)
	takeWide(info.ProxyBypass)
	if info.AccessType != winhttpAccessNamedProxy {
		return "", 0
	}
	return proxy, 0
}

// wininetErrorText explains the most common WinINet error codes of the diagnostic request.
func wininetErrorText(code uintptr) string {
	switch code {
	case 12002:
		return "the request timed out"
	case 12007:
		return "the server name (or proxy name) could not be resolved"
	case 12029:
		return "no connection could be made to the server or the proxy"
	case 12030, 12031:
		return "the connection was closed by the server or the proxy"
	case 12037, 12038, 12044, 12045, 12157, 12175:
		return "a certificate or secure connection (TLS) problem, possibly caused by a proxy that inspects HTTPS traffic"
	case 12057:
		return "the certificate revocation could not be checked"
	case 12166:
		return "the automatic proxy configuration script contains an error"
	case 12167:
		return "the automatic proxy configuration script could not be downloaded"
	case 12180:
		return "automatic proxy detection found no configuration"
	}
	return "error " + strconv.FormatUint(uint64(code), 10)
}

// errnoCode returns the Windows error code of an error from a Call, or 0.
func errnoCode(err error) uintptr {
	if e, ok := err.(syscall.Errno); ok {
		return uintptr(e)
	}
	return 0
}

// httpStatusText explains the HTTP status code of the diagnostic request.
func httpStatusText(code uint32) string {
	switch {
	case code == 407:
		return "the proxy requires a user name and password that cannot be given automatically. Ask the network administrator to allow this URL for the user without a sign-in prompt"
	case code == 403:
		return "access is denied by the server or the proxy (for example a blocked URL or file type)"
	case code == 404 || code == 410:
		return "the file does not exist on the server"
	case code >= 500:
		return "the server or the proxy reported an error"
	case code >= 200 && code < 300:
		return "the URL answers, so the download failed after the connection was made (for example on a redirect, while writing the destination file, or temporarily)"
	}
	return "unexpected answer"
}

// checkURL requests the URL once with the Internet Options settings (like the download), without
// any user interface, and returns a description of the result for the log.
func checkURL(url string) string {
	agent, _ := syscall.UTF16PtrFromString(productName)
	hNet, _, err := procInternetOpenW.Call(uintptr(unsafe.Pointer(agent)), internetOpenTypePreconfig, 0, 0, 0)
	if hNet == 0 {
		return "the check could not be started (" + err.Error() + ")"
	}
	defer procInternetCloseHandle.Call(hNet)
	timeout := uint32(proxyCheckTimeout)
	for _, opt := range []uintptr{internetOptionConnectTO, internetOptionSendTO, internetOptionReceiveTO} {
		procInternetSetOptionW.Call(hNet, opt, uintptr(unsafe.Pointer(&timeout)), 4)
	}

	pURL, _ := syscall.UTF16PtrFromString(url)
	flags := uintptr(internetFlagReload | internetFlagNoCacheWrite | internetFlagNoCookies | internetFlagNoUI)
	hReq, _, err := procInternetOpenUrlW.Call(hNet, uintptr(unsafe.Pointer(pURL)), 0, 0, flags, 0)
	if hReq == 0 {
		return wininetErrorText(errnoCode(err))
	}
	defer procInternetCloseHandle.Call(hReq)

	redirect := ""
	if final := requestURL(hReq); final != "" && !strings.EqualFold(final, url) {
		redirect = " (redirected to " + shortURL(final) + ")"
	}
	lower := strings.ToLower(url)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "the URL can be opened" + redirect
	}
	var status, size uint32 = 0, 4
	r, _, _ := procHttpQueryInfoW.Call(hReq, httpQueryStatusCode|httpQueryFlagNumber,
		uintptr(unsafe.Pointer(&status)), uintptr(unsafe.Pointer(&size)), 0)
	if r == 0 {
		return "the URL answered, but the HTTP status could not be read" + redirect
	}
	return "HTTP status " + strconv.FormatUint(uint64(status), 10) + redirect + ": " + httpStatusText(status)
}

// shortURL removes the query string of a URL and limits it to 150 characters for the log.
func shortURL(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i] + "?..."
	}
	if r := []rune(u); len(r) > 150 {
		u = string(r[:147]) + "..."
	}
	return u
}

// requestURL returns the final URL of a request (after redirects), or "".
func requestURL(hReq uintptr) string {
	buf := make([]uint16, 2048)
	size := uint32(len(buf) * 2)
	if r, _, _ := procInternetQueryOptionW.Call(hReq, internetOptionURL, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// diagnoseDownload is called after a failed download. It only writes to the log.
func diagnoseDownload(s proxySettings, url string) {
	if !s.configured() {
		log(logInfo, "No proxy is configured in Internet Options for this user: the download uses a direct connection.")
	} else {
		// Windows tries the automatic configuration first (script, then detection). When that gives no
		// answer, the manual proxy server is used, unless the host is in the bypass list.
		automatic := false
		if s.script != "" || s.autoDetect {
			proxy, code := proxyForURL(s, url)
			switch {
			case code == 0 && proxy == "":
				log(logInfo, "According to the automatic proxy configuration, this URL is reached directly (no proxy).")
				automatic = true
			case code == 0:
				log(logInfo, "According to the automatic proxy configuration, this URL uses proxy: "+proxy)
				automatic = true
			case code == 12180 && s.script == "":
				log(logInfo, "Automatic proxy detection found no configuration.")
			default:
				log(logWarn, "The proxy for this URL could not be determined from the automatic configuration ("+wininetErrorText(code)+").")
			}
		}
		if !automatic {
			switch {
			case s.server == "":
				log(logInfo, "No proxy server is set: this URL is reached directly.")
			case bypassed(s.bypass, url):
				log(logInfo, "This URL is in the proxy bypass list: it is reached directly, without proxy server "+s.server+".")
			default:
				log(logInfo, "This URL uses the proxy server from Internet Options: "+s.server)
			}
		}
	}
	log(logWarn, "Download check: "+checkURL(url)+".")
}
