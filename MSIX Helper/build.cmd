@echo off
rem Builds MSIXHelper64.exe and MSIXHelper32.exe with version information, manifest and icon.
rem
rem One-time preparation:
rem   go install github.com/tc-hib/go-winres@latest
rem   copy your MainIcon.ico into the winres folder
rem
rem Change the version number only here: it goes into the file properties AND into the log (main.version).
setlocal
rem Always work from the folder of this script, also when started from another folder
cd /d "%~dp0"
set VERSION=0.15.5.0

where go-winres >nul 2>nul
if errorlevel 1 (
  echo go-winres not found. Install it with: go install github.com/tc-hib/go-winres@latest
  exit /b 1
)
if not exist winres\MainIcon.ico (
  echo winres\MainIcon.ico not found in "%CD%". Copy your icon into the winres folder.
  echo Files found in the winres folder:
  dir /b winres
  exit /b 1
)

rem Resources: creates rsrc_windows_amd64.syso and rsrc_windows_386.syso.
rem go build automatically links the .syso file that matches GOARCH.
go-winres make --in winres\winres64.json --arch amd64 --out rsrc --file-version %VERSION% --product-version %VERSION% || goto :error
go-winres make --in winres\winres32.json --arch 386 --out rsrc --file-version %VERSION% --product-version %VERSION% || goto :error

rem -trimpath            : no local source paths in the exe
rem -s -w                : strip symbol and debug information (smaller exe)
rem -H windowsgui        : GUI subsystem, so no console window flashes when started
rem -X main.version=...  : version number shown in the log
set CGO_ENABLED=0
set GOOS=windows
set LDFLAGS=-s -w -H windowsgui -X main.version=%VERSION%

set GOARCH=amd64
go build -trimpath -ldflags "%LDFLAGS%" -o MSIXHelper64.exe . || goto :error

set GOARCH=386
go build -trimpath -ldflags "%LDFLAGS%" -o MSIXHelper32.exe . || goto :error

rem PowerShell host (Powershell action): compiled with the C# compiler that is part of Windows (.NET Framework 4).
rem AnyCPU, so the same MSIXHelperPS.dll is used by MSIXHelper64.exe and MSIXHelper32.exe.
set CSC=%WINDIR%\Microsoft.NET\Framework64\v4.0.30319\csc.exe
if not exist "%CSC%" set CSC=%WINDIR%\Microsoft.NET\Framework\v4.0.30319\csc.exe
set SMA=%WINDIR%\Microsoft.NET\assembly\GAC_MSIL\System.Management.Automation\v4.0_3.0.0.0__31bf3856ad364e35\System.Management.Automation.dll
if not exist "%SMA%" (
  echo System.Management.Automation.dll ^(Windows PowerShell 5.1^) not found: %SMA%
  goto :error
)
"%CSC%" /nologo /target:library /platform:anycpu /optimize+ /out:MSIXHelperPS.dll /reference:"%SMA%" MSIXHelperPS.cs || goto :error

echo.
echo Build %VERSION% OK:
dir /b MSIXHelper*.exe MSIXHelperPS.dll
goto :eof

:error
echo Build FAILED
exit /b 1
