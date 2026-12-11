@echo off
REM cnetwork Windows build script.
REM
REM ASCII only, on purpose. cmd.exe parses .bat files using the system
REM code page (GBK on Chinese Windows), not UTF-8. Non-ASCII text here
REM gets mangled into byte sequences that can contain & or |, which turns
REM REM comments into executed commands. Keep explanations in README.md.
REM
REM GUI must be built with -H windowsgui, otherwise a console window
REM shows up next to it every time. The tradeoff is no stdout/stderr,
REM so the GUI logs to %LOCALAPPDATA%\cnetwork\gui.log instead.
REM
REM The daemon stays on the console subsystem: it has to be usable from
REM the command line (cnetworkd list / doctor / config check).
REM
REM Icons need no extra step. rsrc_windows_amd64.syso is committed and
REM go build links it automatically based on the filename suffix.

setlocal
cd /d "%~dp0"

echo [1/2] Building daemon...
go build -o bin\cnetworkd.exe .\cmd\cnetworkd
if errorlevel 1 goto fail

echo [2/2] Building GUI (no console window)...
cd gui
go build -ldflags "-H windowsgui" -o ..\bin\cnetwork-gui.exe .
if errorlevel 1 goto fail
cd ..

echo.
echo Done. Binaries in bin\:
dir /b bin\*.exe
echo.
echo To deploy: copy cnetworkd.exe and cnetwork-gui.exe together into the
echo same folder. The GUI looks for the daemon next to itself. Config is
echo created on first run under %%LOCALAPPDATA%%\cnetwork\ - do not copy it.
echo.
echo Run "bin\cnetworkd.exe doctor" first on a new machine.
goto end

:fail
echo.
echo BUILD FAILED
exit /b 1

:end
